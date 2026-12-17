package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/company"
	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/runtime"
	"github.com/codentient/nereus/internal/store"
	"github.com/codentient/nereus/internal/tasks"
)

func newTestStore(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestServer(t *testing.T) *httptest.Server {
	srv, _ := newTestServerWithDB(t)
	return srv
}

func newTestServerWithDB(t *testing.T) (*httptest.Server, *sql.DB) {
	t.Helper()
	db := newTestStore(t)
	return newTestServerWithStore(t, db), db
}

func newTestServerWithStore(t *testing.T, db *sql.DB) *httptest.Server {
	t.Helper()
	return newTestServerWithStoreAndBus(t, db, events.New())
}

// newTestServerWithStoreAndBus builds a server whose change bus the test
// can reach, for the SSE endpoint's tests.
func newTestServerWithStoreAndBus(t *testing.T, db *sql.DB, bus *events.Bus) *httptest.Server {
	t.Helper()
	return newTestServerWithStoreAndCatalog(t, db, bus, &fakeCatalog{})
}

// newTestServerWithStoreAndCatalog builds a server whose model catalog the
// test controls, for the model-field fragment's tests.
func newTestServerWithStoreAndCatalog(t *testing.T, db *sql.DB, bus *events.Bus, catalog runner.ModelCatalog) *httptest.Server {
	t.Helper()
	app, err := New(Templates, db, company.NewService(db), orgchart.NewService(db), tasks.NewService(db), runtime.New(db, jobs.New(db), nopRunner{}), catalog, bus)
	require.NoError(t, err)
	mux := http.NewServeMux()
	app.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// Redirects are asserted, not followed: every flow ends in an explicit
	// GET of the Location the handler chose.
	srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return srv
}

// fakeCatalog is a test ModelCatalog: it answers with what the test queued
// and records the providers asked for.
type fakeCatalog struct {
	models   []string
	err      error
	askedFor []string
}

func (f *fakeCatalog) Models(_ context.Context, provider string) ([]string, error) {
	f.askedFor = append(f.askedFor, provider)
	return f.models, f.err
}

// nopRunner is a runner that does nothing: the web tests drive the
// governance surface (approvals, budgets), never an agent run, so the
// runtime's runner is never invoked.
type nopRunner struct{}

func (nopRunner) Run(context.Context, runner.Spec, *runner.Task) (runner.Result, error) {
	return runner.Result{}, nil
}

func postForm(t *testing.T, srv *httptest.Server, path string, values url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
		strings.NewReader(values.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func get(t *testing.T, srv *httptest.Server, path string) *http.Response {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// createCompany posts the create form and returns the new company id.
func createCompany(t *testing.T, srv *httptest.Server, name, goal string) int64 {
	t.Helper()
	resp := postForm(t, srv, "/companies", url.Values{"name": {name}, "goal": {goal}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	id, err := strconv.ParseInt(strings.TrimPrefix(resp.Header.Get("Location"), "/companies/"), 10, 64)
	require.NoError(t, err)
	return id
}

func TestHomeRendersShell(t *testing.T) {
	srv := newTestServer(t)

	resp := get(t, srv, "/")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
	html := body(t, resp)
	assert.Contains(t, html, `class="topbar"`)
	assert.Contains(t, html, `aria-current="page">Board</a>`)
	assert.Contains(t, html, "No companies yet")
	assert.Contains(t, html, `/static/css/app.css`)
	assert.Contains(t, html, `/static/vendor/htmx.min.js`)
}

func TestStaticAssetsAreServed(t *testing.T) {
	srv := newTestServer(t)
	for path, want := range map[string]string{
		"/static/css/app.css":        "Hallmark",
		"/static/css/tokens.css":     "--color-accent",
		"/static/vendor/htmx.min.js": "htmx",
		"/static/vendor/sse.js":      "sse",
		"/static/vendor/LICENSE":     "Zero-Clause",
	} {
		resp := get(t, srv, path)
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Contains(t, body(t, resp), want, path)
	}
}

func TestUnknownStaticPathIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	resp := get(t, srv, "/static/nope.css")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestNewRejectsBrokenTemplates(t *testing.T) {
	fsys := fstest.MapFS{
		"templates/layout.html": &fstest.MapFile{Data: []byte(`{{define "page"}}<!doctype html>{{template "content" .}}{{end}}`)},
		"templates/home.html":   &fstest.MapFile{Data: []byte(`{{define "content"}}{{`)},
	}
	// Every other page parses cleanly, so the failure is the broken one.
	for _, name := range pages {
		if name == "home" {
			continue
		}
		fsys["templates/"+name+".html"] = &fstest.MapFile{Data: []byte(`{{define "content"}}ok{{end}}`)}
	}
	_, err := New(fsys, nil, nil, nil, nil, nil, nil, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "parse templates")
}

func TestHomeLogsRenderFailure(t *testing.T) {
	// A template that errors at execution time: home must not panic, and
	// the failure must not stream a truncated page — the operator gets a
	// clean 500 while slog carries the template error.
	app := &App{
		tmpl: map[string]*template.Template{
			"home": template.Must(template.New("page").Parse(`{{define "page"}}{{.Nope.Deeper}}{{end}}`)),
		},
		svc: company.NewService(newTestStore(t)),
	}
	rec := httptest.NewRecorder()
	app.home(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "internal error\n", rec.Body.String(), "no partial page ships")
}

// TestSSEDataNormalizesCarriageReturns: the SSE protocol treats a bare
// carriage return as a line break too, so CR and CRLF inside rendered
// HTML must not split the data frame.
func TestSSEDataNormalizesCarriageReturns(t *testing.T) {
	assert.Equal(t, "a\ndata: b\ndata: c\ndata: d", sseData("a\r\nb\rc\nd"))
}

func TestNonGetOnRootIsRejected(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.Client().Post(srv.URL+"/", "text/plain", strings.NewReader("x"))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

func TestNewCompanyFormRenders(t *testing.T) {
	srv := newTestServer(t)

	resp := get(t, srv, "/companies/new")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	html := body(t, resp)
	assert.Contains(t, html, `action="/companies"`)
	assert.Contains(t, html, `name="name"`)
	assert.Contains(t, html, `name="goal"`)
}

func TestCreateCompanyRedirectsToCompanyPage(t *testing.T) {
	srv := newTestServer(t)

	id := createCompany(t, srv, "Acme", "Ship the product")
	resp := get(t, srv, "/companies/"+strconv.FormatInt(id, 10))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	html := body(t, resp)
	assert.Contains(t, html, "Acme")
	assert.Contains(t, html, "Ship the product")
	assert.Contains(t, html, "No ledger entries yet.")

	// The board now lists the company.
	html = body(t, get(t, srv, "/"))
	assert.Contains(t, html, "Acme")
	assert.NotContains(t, html, "No companies yet")
}

func TestCreateCompanyWithoutGoalIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)

	resp := postForm(t, srv, "/companies", url.Values{"name": {"Acme"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "company needs a goal")

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM companies`).Scan(&count))
	assert.Zero(t, count, "a rejected create must leave no company behind")
}

func TestCompanySwitchingScopesViews(t *testing.T) {
	srv, db := newTestServerWithDB(t)

	a := createCompany(t, srv, "Alpha", "first company")
	b := createCompany(t, srv, "Beta", "second company")
	svc := company.NewService(db)
	_, err := svc.RecordEntry(t.Context(), a, company.KindExpense, 111, "alpha spend")
	require.NoError(t, err)
	_, err = svc.RecordEntry(t.Context(), b, company.KindExpense, 222, "beta spend")
	require.NoError(t, err)

	// Visiting Beta makes it active: the cookie carries it, and Beta's page
	// shows only Beta's ledger.
	resp := get(t, srv, "/companies/"+strconv.FormatInt(b, 10))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var active *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == companyCookie {
			active = c
		}
	}
	require.NotNil(t, active, "visiting a company page makes it active")
	assert.Equal(t, strconv.FormatInt(b, 10), active.Value)

	html := body(t, resp)
	assert.Contains(t, html, "beta spend")
	assert.NotContains(t, html, "alpha spend")

	// With the cookie, the board marks Beta active in the switcher.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	req.AddCookie(active)
	resp2, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp2.Body.Close() }()
	assert.Contains(t, body(t, resp2),
		`href="/companies/`+strconv.FormatInt(b, 10)+`" aria-current="true"`)
}

func TestRecordExpenseUpdatesBalanceAndAudits(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	resp := postForm(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/ledger", url.Values{
		"kind":        {"expense"},
		"amount":      {"12.50"},
		"description": {"model spend"},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/companies/"+strconv.FormatInt(id, 10), resp.Header.Get("Location"))

	html := body(t, get(t, srv, "/companies/"+strconv.FormatInt(id, 10)))
	assert.Contains(t, html, "model spend")
	assert.Contains(t, html, "12.50")
	// Balance is 0 - 12.50 = -12.50.
	assert.Contains(t, html, "-12.50")

	var eventType string
	require.NoError(t, db.QueryRow(
		`SELECT event_type FROM audit_events WHERE company_id = ? ORDER BY id DESC LIMIT 1`,
		id).Scan(&eventType))
	assert.Equal(t, "ledger.recorded", eventType)
}

func TestRecordEntryWithBadAmountIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	for _, amount := range []string{"", "abc", "-5", "1.234", "0"} {
		resp := postForm(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/ledger", url.Values{
			"kind": {"expense"}, "amount": {amount}, "description": {"x"},
		})
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, amount)
		assert.Contains(t, body(t, resp), "amount", amount)
	}

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM ledger_entries`).Scan(&count))
	assert.Zero(t, count, "rejected entries must leave no row behind")
}

func TestRecordEntryUnknownCompanyIsNotFound(t *testing.T) {
	srv := newTestServer(t)

	resp := postForm(t, srv, "/companies/9999/ledger", url.Values{
		"kind": {"expense"}, "amount": {"1.00"}, "description": {"x"},
	})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestCompanyPageWithBadOrUnknownIDIsNotFound(t *testing.T) {
	srv := newTestServer(t)

	for _, path := range []string{"/companies/abc", "/companies/9999", "/companies/-1", "/companies/0"} {
		resp := get(t, srv, path)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, path)
	}
}

func TestCrossOriginMutationIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)

	// A browser sends Origin on every cross-site POST; a mismatch is CSRF
	// or DNS rebinding and must be refused.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/companies",
		strings.NewReader(url.Values{"name": {"Evil"}, "goal": {"x"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM companies`).Scan(&count))
	assert.Zero(t, count, "the rejected mutation must not land")

	// Same-origin POSTs carry a matching Origin and go through.
	req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/companies",
		strings.NewReader(url.Values{"name": {"Acme"}, "goal": {"ship"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp2, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp2.Body.Close() }()
	assert.Equal(t, http.StatusSeeOther, resp2.StatusCode)
}

func TestStoreFailureIsInternalError(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	require.NoError(t, db.Close())

	resp := get(t, srv, "/")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestMalformedFormsAreRejected(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Acme", "goal")

	// A body that is not valid urlencoded form data fails at ParseForm,
	// before any handler logic.
	for _, path := range []string{"/companies", "/companies/" + strconv.FormatInt(id, 10) + "/ledger"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
			strings.NewReader("%zz"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		func() {
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, path)
		}()
	}
}

func TestRecordEntryGuards(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	path := "/companies/" + strconv.FormatInt(id, 10) + "/ledger"

	// Cross-origin mutations are refused before anything lands.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
		strings.NewReader(url.Values{"kind": {"expense"}, "amount": {"1.00"}, "description": {"x"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	func() {
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	}()

	// A bad company id in the path is a 404, not a 500.
	resp = postForm(t, srv, "/companies/abc/ledger", url.Values{
		"kind": {"expense"}, "amount": {"1.00"}, "description": {"x"},
	})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// A kind the ledger does not know is a validation error on the form.
	resp = postForm(t, srv, path, url.Values{
		"kind": {"transfer"}, "amount": {"1.00"}, "description": {"x"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "ledger kind")

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM ledger_entries`).Scan(&count))
	assert.Zero(t, count, "no rejected entry may land")
}

func TestStoreFailureOnEveryPath(t *testing.T) {
	db := newTestStore(t)
	srv := newTestServerWithStore(t, db)
	id := createCompany(t, srv, "Acme", "goal")
	require.NoError(t, db.Close())

	// Mutations against a dead store are server errors, not form errors.
	resp := postForm(t, srv, "/companies", url.Values{"name": {"Beta"}, "goal": {"x"}})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	resp = postForm(t, srv, "/companies/"+strconv.FormatInt(id, 10)+"/ledger", url.Values{
		"kind": {"expense"}, "amount": {"1.00"}, "description": {"x"},
	})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	resp = get(t, srv, "/companies/"+strconv.FormatInt(id, 10))
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	// The shell is best-effort: a dead switcher list must not take the form
	// page down.
	resp = get(t, srv, "/companies/new")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestCorruptActiveCookieIsIgnored(t *testing.T) {
	srv := newTestServer(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	req.AddCookie(&http.Cookie{Name: companyCookie, Value: "not-a-number"})
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body(t, resp), "No companies yet")
}

func TestParseAmountRejectsNonMoney(t *testing.T) {
	for _, in := range []string{"", "abc", "-5", "1.234", "0", "00.000", "1e5", "1 2", "99999999999999999999"} {
		_, err := parseAmount(in)
		assert.Error(t, err, in)
	}
}

func hireForm(t *testing.T, srv *httptest.Server, companyID int64, name, managerID string) *http.Response {
	t.Helper()
	return postForm(t, srv, fmt.Sprintf("/companies/%d/org/hire", companyID), url.Values{
		"name":         {name},
		"role_title":   {"research analyst"},
		"capabilities": {"researches topics when a task needs sources"},
		"provider":     {"anthropic"},
		"model":        {"claude-sonnet-4-5"},
		"instructions": {"Verify every claim."},
		"manager_id":   {managerID},
	})
}

func agentID(t *testing.T, db *sql.DB, companyID int64, name string) int64 {
	t.Helper()
	var id int64
	err := db.QueryRow(`SELECT id FROM agents WHERE company_id = ? AND name = ?`, companyID, name).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestOrgPageEmptyStateThenHire(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	resp := get(t, srv, fmt.Sprintf("/companies/%d/org", id))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body(t, resp), "No agents yet")

	resp = hireForm(t, srv, id, "Aria", "")
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, fmt.Sprintf("/companies/%d/org", id), resp.Header.Get("Location"))

	resp = get(t, srv, fmt.Sprintf("/companies/%d/org", id))
	page := body(t, resp)
	assert.Contains(t, page, "Aria")
	assert.Contains(t, page, "research analyst")
	assert.NotContains(t, page, "No agents yet")

	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM agents WHERE company_id = ?`, id).Scan(&status))
	assert.Equal(t, "active", status)
}

func TestHireValidationAndDuplicateOnWeb(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	resp := hireForm(t, srv, id, "   ", "")
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "needs a name")

	resp = hireForm(t, srv, id, "Aria", "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	resp = hireForm(t, srv, id, "Aria", "")
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "already works here")

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agents`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestReassignAndTerminateOnWeb(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")
	scout := agentIDAfterHire(t, srv, db, id, "Scout", strconv.FormatInt(aria, 10))
	hireForm(t, srv, id, "Analyst", strconv.FormatInt(scout, 10))

	// A cycle is refused with a readable message on the org page: Aria
	// cannot report to a chain of her own reports.
	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/manager", id, aria),
		url.Values{"manager_id": {strconv.FormatInt(scout, 10)}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "own reports")

	// Move Scout to the top: the tree flattens by one level.
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/manager", id, scout), url.Values{"manager_id": {}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	var manager sql.NullInt64
	require.NoError(t, db.QueryRow(`SELECT manager_id FROM agents WHERE id = ?`, scout).Scan(&manager))
	assert.False(t, manager.Valid)

	// Terminate removes Scout from the chart but keeps the history row.
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/terminate", id, scout), url.Values{})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	resp = get(t, srv, fmt.Sprintf("/companies/%d/org", id))
	page := body(t, resp)
	assert.NotContains(t, page, ">Scout<")
	assert.Contains(t, page, "Aria")

	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM agents WHERE id = ?`, scout).Scan(&status))
	assert.Equal(t, "terminated", status)
}

func TestEditConfigOnWeb(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/config", id, aria), url.Values{
		"role_title":   {"COO"},
		"capabilities": {"runs the company"},
		"provider":     {"anthropic"},
		"model":        {"claude-opus-4-6"},
		"instructions": {"Delegate everything."},
	})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)

	var model, instructions string
	require.NoError(t, db.QueryRow(`SELECT model, instructions FROM agents WHERE id = ?`, aria).Scan(&model, &instructions))
	assert.Equal(t, "claude-opus-4-6", model)
	assert.Equal(t, "Delegate everything.", instructions)

	resp = get(t, srv, fmt.Sprintf("/companies/%d/org", id))
	assert.Contains(t, body(t, resp), "claude-opus-4-6")
}

func TestOrgRoutesScopeAgentsToCompany(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	a := createCompany(t, srv, "Acme", "goal")
	b := createCompany(t, srv, "Beta", "goal")
	aria := agentIDAfterHire(t, srv, db, a, "Aria", "")

	// Aria belongs to Acme: Beta's page cannot terminate or edit her.
	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/terminate", b, aria), url.Values{})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/config", b, aria), url.Values{
		"role_title": {"x"}, "capabilities": {"x"}, "provider": {"anthropic"}, "model": {"x"}, "instructions": {"x"},
	})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestOrgRouteGuards(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	// Bad path ids answer 404 before any service call.
	resp := get(t, srv, "/companies/abc/org")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = postForm(t, srv, "/companies/1/org/agents/abc/terminate", url.Values{})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = get(t, srv, "/companies/999/org")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = hireForm(t, srv, 999, "Aria", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// An unparseable manager choice is a 422 on the org page.
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/manager", id, aria),
		url.Values{"manager_id": {"abc"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "manager must be a valid agent")
	resp = hireForm(t, srv, id, "Scout", "0")
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)

	// Every mutation refuses a cross-origin POST and a malformed body.
	for _, path := range []string{
		fmt.Sprintf("/companies/%d/org/hire", id),
		fmt.Sprintf("/companies/%d/org/agents/%d/config", id, aria),
		fmt.Sprintf("/companies/%d/org/agents/%d/manager", id, aria),
		fmt.Sprintf("/companies/%d/org/agents/%d/terminate", id, aria),
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
			strings.NewReader(url.Values{"name": {"X"}}.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://evil.example")
		resp, err = srv.Client().Do(req)
		require.NoError(t, err)
		func() {
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, path)
		}()

		req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
			strings.NewReader("%zz"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err = srv.Client().Do(req)
		require.NoError(t, err)
		func() {
			defer func() { _ = resp.Body.Close() }()
			// terminate takes no form body, so a malformed one still
			// parses as an empty form and proceeds.
			assert.Contains(t, []int{http.StatusBadRequest, http.StatusSeeOther}, resp.StatusCode, path)
		}()
	}
}

func TestOrgPageStoreFailure(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")
	require.NoError(t, db.Close())

	// Org reads and mutations against a dead store are server errors.
	resp := get(t, srv, fmt.Sprintf("/companies/%d/org", id))
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp = hireForm(t, srv, id, "Scout", "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/config", id, aria), url.Values{
		"role_title": {"x"}, "capabilities": {"x"}, "provider": {"anthropic"}, "model": {"x"}, "instructions": {"x"},
	})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/manager", id, aria), url.Values{"manager_id": {}})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/terminate", id, aria), url.Values{})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

// agentIDAfterHire hires through the web form and returns the agent id.
func agentIDAfterHire(t *testing.T, srv *httptest.Server, db *sql.DB, companyID int64, name, managerID string) int64 {
	t.Helper()
	resp := hireForm(t, srv, companyID, name, managerID)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	return agentID(t, db, companyID, name)
}

func TestMoneyFormatsCentsExactly(t *testing.T) {
	for cents, want := range map[int64]string{
		0: "0.00", 5: "0.05", 1250: "12.50", 100000: "1000.00", -1250: "-12.50", -5: "-0.05",
	} {
		assert.Equal(t, want, money(cents))
	}
}

func TestParseAmountAcceptsHumanDecimals(t *testing.T) {
	for in, want := range map[string]int64{
		"12": 1200, "12.5": 1250, "12.50": 1250, "0.05": 5, " 7.25 ": 725, "1000000.01": 100000001,
	} {
		got, err := parseAmount(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
}

func taskStatusPath(companyID, taskID int64) string {
	return fmt.Sprintf("/companies/%d/tasks/%d/status", companyID, taskID)
}

func taskAssignPath(companyID, taskID int64) string {
	return fmt.Sprintf("/companies/%d/tasks/%d/assign", companyID, taskID)
}

func taskCommentPath(companyID, taskID int64) string {
	return fmt.Sprintf("/companies/%d/tasks/%d/comments", companyID, taskID)
}

// taskIDAfterCreate creates a task through the board form and returns the
// id from the redirect the success answers with.
func taskIDAfterCreate(t *testing.T, srv *httptest.Server, companyID int64, title, parentID, assignee string) int64 {
	t.Helper()
	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", companyID), url.Values{
		"title":       {title},
		"description": {"a description"},
		"parent_id":   {parentID},
		"assignee":    {assignee},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	location := resp.Header.Get("Location")
	id, err := strconv.ParseInt(location[strings.LastIndex(location, "/")+1:], 10, 64)
	require.NoError(t, err)
	return id
}

func taskStatusOf(t *testing.T, db *sql.DB, taskID int64) string {
	t.Helper()
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status))
	return status
}

func TestTaskBoardCreateAndDetail(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "Ship the open control plane")
	parent := taskIDAfterCreate(t, srv, id, "Grow signups by 100", "", "")
	child := taskIDAfterCreate(t, srv, id, "Draft the launch plan", strconv.FormatInt(parent, 10), "operator")

	board := body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks", id)))
	assert.Contains(t, board, "Task board")
	assert.Contains(t, board, "Grow signups by 100")
	assert.Contains(t, board, fmt.Sprintf(`href="/companies/%d/tasks/%d"`, id, child))
	assert.Contains(t, board, `name="parent_id"`)

	detail := body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, child)))
	assert.Contains(t, detail, "Draft the launch plan")
	assert.Contains(t, detail, "Why:")
	assert.Contains(t, detail, "Grow signups by 100")
	assert.Contains(t, detail, "Operator")
	assert.Equal(t, "todo", taskStatusOf(t, db, child))

	var events int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM audit_events WHERE event_type = 'task.created'`).Scan(&events))
	assert.Equal(t, 2, events)
}

func TestTaskCreateValidation(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	other := createCompany(t, srv, "Globex", "goal")
	foreign := taskIDAfterCreate(t, srv, other, "Theirs", "", "")

	// A parent from another company breaks the chain to the goal.
	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{
		"title":     {"Mine"},
		"parent_id": {strconv.FormatInt(foreign, 10)},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "parent chain")

	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"Mine"}, "parent_id": {"abc"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "parent must be a valid task")

	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"Mine"}, "assignee": {"zz"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "assignee must be an agent or the operator")

	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"   "}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "a task needs a title")

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM tasks WHERE company_id = ?`, id).Scan(&count))
	assert.Zero(t, count)
}

func TestTaskCancelChoiceFlow(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	parent := taskIDAfterCreate(t, srv, id, "Parent", "", "")
	child := taskIDAfterCreate(t, srv, id, "Child", strconv.FormatInt(parent, 10), "")

	// Cancelling with an active subtask comes back as the choice.
	resp := postForm(t, srv, taskStatusPath(id, parent), url.Values{"status": {"cancelled"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	html := body(t, resp)
	assert.Contains(t, html, "Cancel the subtasks too")
	assert.Contains(t, html, "Child")
	assert.Contains(t, html, fmt.Sprintf(`name="subtask_ids" value="%d"`, child))

	// Keeping them cancels only the parent.
	resp = postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"keep"},
	})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "todo", taskStatusOf(t, db, child))

	// A choice naming a stranger is rejected before anything moves.
	resp = postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"cancel"},
		"subtask_ids": {strconv.FormatInt(child+999, 10)},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "not one of the active subtasks")
	assert.Equal(t, "todo", taskStatusOf(t, db, child))

	// The applied choice cancels exactly the listed subtask.
	resp = postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"cancel"},
		"subtask_ids": {strconv.FormatInt(child, 10)},
	})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "cancelled", taskStatusOf(t, db, child))
	assert.Equal(t, "cancelled", taskStatusOf(t, db, parent))
}

func TestTaskAssignAndComment(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")
	tid := taskIDAfterCreate(t, srv, id, "Research the market", "", "")

	resp := postForm(t, srv, taskAssignPath(id, tid), url.Values{"assignee": {strconv.FormatInt(aria, 10)}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Contains(t, body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid))), "Aria")

	resp = postForm(t, srv, taskCommentPath(id, tid), url.Values{"body": {"First update."}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	thread := body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid)))
	assert.Contains(t, thread, "First update.")
	assert.Contains(t, thread, "Operator")

	resp = postForm(t, srv, taskCommentPath(id, tid), url.Values{"body": {"  "}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "a comment needs a body")

	// Assigned work leaves the needs-attention view; unassigning brings it back.
	attention := body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", id)))
	assert.NotContains(t, attention, "Research the market")
	require.NoError(t, postForm(t, srv, taskAssignPath(id, tid), url.Values{"assignee": {""}}).Body.Close())
	attention = body(t, get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", id)))
	assert.Contains(t, attention, "Research the market")
	assert.Contains(t, attention, "unassigned")

	// A stranger agent cannot be assigned.
	resp = postForm(t, srv, taskAssignPath(id, tid), url.Values{"assignee": {"9999"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "active agent")
}

func TestTaskRoutesScopeAndGuard(t *testing.T) {
	srv, _ := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	other := createCompany(t, srv, "Globex", "goal")
	tid := taskIDAfterCreate(t, srv, id, "T", "", "")

	// Another company's view of the task answers 404, as does a bad id.
	assert.Equal(t, http.StatusNotFound, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", other, tid)).StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid+999)).StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, "/companies/abc/tasks").StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, fmt.Sprintf("/companies/%d/tasks/xyz", id)).StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", other+999)).StatusCode)

	// Every mutation refuses a cross-origin POST and a malformed body.
	for _, path := range []string{
		fmt.Sprintf("/companies/%d/tasks", id),
		taskStatusPath(id, tid),
		taskAssignPath(id, tid),
		taskCommentPath(id, tid),
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
			strings.NewReader(url.Values{"title": {"X"}}.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://evil.example")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		func() {
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, path)
		}()

		req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path,
			strings.NewReader("%zz"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err = srv.Client().Do(req)
		require.NoError(t, err)
		func() {
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, path)
		}()
	}
}

func TestTaskStoreFailure(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	tid := taskIDAfterCreate(t, srv, id, "T", "", "")
	require.NoError(t, db.Close())

	for _, request := range []func() *http.Response{
		func() *http.Response { return get(t, srv, fmt.Sprintf("/companies/%d/tasks", id)) },
		func() *http.Response { return get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid)) },
		func() *http.Response { return get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", id)) },
		func() *http.Response {
			return postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"T"}})
		},
		func() *http.Response {
			return postForm(t, srv, taskStatusPath(id, tid), url.Values{"status": {"done"}})
		},
		func() *http.Response {
			return postForm(t, srv, taskAssignPath(id, tid), url.Values{"assignee": {""}})
		},
		func() *http.Response {
			return postForm(t, srv, taskCommentPath(id, tid), url.Values{"body": {"x"}})
		},
	} {
		assert.Equal(t, http.StatusInternalServerError, request().StatusCode)
	}
}

func TestTaskChoiceFormGuards(t *testing.T) {
	srv, _ := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	parent := taskIDAfterCreate(t, srv, id, "Parent", "", "")
	taskIDAfterCreate(t, srv, id, "Child", strconv.FormatInt(parent, 10), "")

	// An unreadable choice, or one naming no subtasks, is operator-fixable.
	resp := postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"maybe"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "subtask choice must be cancel or keep")

	resp = postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"cancel"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "cancelling the subtasks needs their ids")

	resp = postForm(t, srv, taskStatusPath(id, parent), url.Values{
		"status": {"cancelled"}, "subtask_choice": {"cancel"}, "subtask_ids": {"abc"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "subtask ids must be valid")

	resp = postForm(t, srv, taskAssignPath(id, parent), url.Values{"assignee": {"zz"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "assignee must be an agent or the operator")

	// A missing task answers 404 on every mutation.
	assert.Equal(t, http.StatusNotFound, postForm(t, srv, taskStatusPath(id, parent+999), url.Values{"status": {"done"}}).StatusCode)
	assert.Equal(t, http.StatusNotFound, postForm(t, srv, taskAssignPath(id, parent+999), url.Values{"assignee": {""}}).StatusCode)
	assert.Equal(t, http.StatusNotFound, postForm(t, srv, taskCommentPath(id, parent+999), url.Values{"body": {"x"}}).StatusCode)

	// A company that does not exist answers 404 on create.
	assert.Equal(t, http.StatusNotFound, postForm(t, srv, "/companies/999/tasks", url.Values{"title": {"T"}}).StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, "/companies/999/tasks").StatusCode)
	assert.Equal(t, http.StatusNotFound, get(t, srv, "/companies/999/tasks/1").StatusCode)
}

func TestTaskRenderFailures(t *testing.T) {
	// Each probe breaks exactly one read the page depends on.
	probes := map[string]func(t *testing.T, srv *httptest.Server, db *sql.DB, id int64){
		"board": func(t *testing.T, srv *httptest.Server, db *sql.DB, id int64) {
			_, err := db.ExecContext(t.Context(), `DROP TABLE tasks`)
			require.NoError(t, err)
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks", id)).StatusCode)
		},
		"attention": func(t *testing.T, srv *httptest.Server, db *sql.DB, id int64) {
			_, err := db.ExecContext(t.Context(), `DROP TABLE tasks`)
			require.NoError(t, err)
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", id)).StatusCode)
		},
		"detail": func(t *testing.T, srv *httptest.Server, db *sql.DB, id int64) {
			_, err := db.ExecContext(t.Context(), `DROP TABLE task_comments`)
			require.NoError(t, err)
			tid := taskIDAfterCreate(t, srv, id, "T", "", "")
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid)).StatusCode)
		},
		"members": func(t *testing.T, srv *httptest.Server, db *sql.DB, id int64) {
			// The task comes first: with agents gone, SQLite refuses any
			// task insert against the missing foreign parent.
			tid := taskIDAfterCreate(t, srv, id, "T", "", "")
			_, err := db.ExecContext(t.Context(), `DROP TABLE agents`)
			require.NoError(t, err)
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks/%d", id, tid)).StatusCode)
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks", id)).StatusCode)
			assert.Equal(t, http.StatusInternalServerError, get(t, srv, fmt.Sprintf("/companies/%d/tasks/attention", id)).StatusCode)
		},
	}
	for name, probe := range probes {
		t.Run(name, func(t *testing.T) {
			srv, db := newTestServerWithDB(t)
			id := createCompany(t, srv, "Acme", "goal")
			probe(t, srv, db, id)
		})
	}
}

// A DNS-rebinding page sends its own domain as both Origin and Host; the
// guard compares against reachable hosts and ignores the Host header, so
// the mutation is rejected.
func TestOriginGuardIgnoresHostHeader(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+fmt.Sprintf("/companies/%d/tasks", id), strings.NewReader(url.Values{"title": {"T"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.test:7331")
	req.Host = "evil.test:7331"
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	var companies int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM companies`).Scan(&companies))
	assert.Equal(t, 1, companies)
}

func TestSameOriginAllowlist(t *testing.T) {
	app := &App{}
	cases := []struct {
		origin string
		local  string
		want   bool
	}{
		{"", "", true},
		{"http://127.0.0.1:7331", "", true},
		{"http://localhost:7331", "", true},
		{"http://[::1]:7331", "", true},
		{"http://evil.test:7331", "", false},
		{"ftp://localhost:7331", "", false},
		{"not a url", "", false},
		{"http://192.0.2.7:7331", "192.0.2.7:7331", true},
		{"http://192.0.2.7:7331", "", false},
		{"http://192.0.2.7:7331", "192.0.2.8:7331", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.local != "" {
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, testAddr(c.local)))
		}
		w := httptest.NewRecorder()
		assert.Equal(t, c.want, app.sameOrigin(w, r), "origin %q local %q", c.origin, c.local)
	}
}

// testAddr is a net.Addr for the allowlist unit tests.
type testAddr string

func (a testAddr) Network() string { return "tcp" }
func (a testAddr) String() string  { return string(a) }

// A form over the cap is rejected at the parse boundary: the mutation
// never lands.
func TestBodyCapRejectsHugeForm(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	big := strings.Repeat("a", maxBodyBytes+1)
	resp, err := srv.Client().Post(srv.URL+"/companies", "application/x-www-form-urlencoded",
		strings.NewReader(url.Values{"name": {"Acme"}, "goal": {big}}.Encode()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	var companies int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM companies`).Scan(&companies))
	assert.Equal(t, 0, companies)
}

// --- governance page helpers ---

func govPath(companyID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) + "/governance"
}

func decidePath(companyID, approvalID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) +
		"/approvals/" + strconv.FormatInt(approvalID, 10) + "/decide"
}

func agentBudgetPath(companyID, agentID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) +
		"/org/agents/" + strconv.FormatInt(agentID, 10) + "/budget"
}

func taskBudgetPath(companyID, taskID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) +
		"/tasks/" + strconv.FormatInt(taskID, 10) + "/budget"
}

// seedAgentSQL inserts an active agent directly, mirroring what Hire
// produces, so governance tests build a chart without the hire form.
func seedAgentSQL(t *testing.T, db *sql.DB, companyID int64, name string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO agents (company_id, name, role_title, capabilities, provider, model, instructions)
		VALUES (?, ?, 'analyst', 'research', 'anthropic', 'claude-sonnet-4-5', 'work')
		RETURNING id`, companyID, name).Scan(&id))
	return id
}

// seedTaskSQL creates a top-level task through the domain service.
func seedTaskSQL(t *testing.T, db *sql.DB, companyID int64, title string) int64 {
	t.Helper()
	tk, err := tasks.NewService(db).Create(t.Context(), companyID, nil, title, "a description", audit.Operator, nil, nil)
	require.NoError(t, err)
	return tk.ID
}

// seedWaitingApproval inserts a run parked on a pending approval, the
// state the governance decide form acts on, and returns both ids.
func seedWaitingApproval(t *testing.T, db *sql.DB, companyID, agentID int64) (runID, approvalID int64) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO runs (company_id, agent_id, trigger_kind, status) VALUES (?, ?, ?, 'waiting_approval') RETURNING id`,
		companyID, agentID, runner.TriggerHeartbeat).Scan(&runID))
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO approvals (company_id, run_id, question, proposed_action) VALUES (?, ?, 'ship it?', 'deploy v2') RETURNING id`,
		companyID, runID).Scan(&approvalID))
	return runID, approvalID
}

func budgetCapOf(t *testing.T, db *sql.DB, table string, id int64) sql.NullInt64 {
	t.Helper()
	var stored sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT budget_cap_cents FROM `+table+` WHERE id = ?`, id).Scan(&stored))
	return stored
}

func TestGovernancePageRendersEmptyState(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Acme", "grow")

	resp := get(t, srv, govPath(id))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	html := body(t, resp)
	assert.Contains(t, html, "Governance")
	assert.Contains(t, html, "Approvals and budgets for Acme.")
	assert.Contains(t, html, "Nothing is waiting on you.")
	assert.Contains(t, html, "No active agents yet.")
	assert.Contains(t, html, "No tasks yet.")
	assert.Contains(t, html, "No wakes were skipped for budget.")
	assert.Contains(t, html, "No decisions recorded yet.")
}

func TestGovernanceDenyApprovalEndsRun(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")
	runID, approvalID := seedWaitingApproval(t, db, id, agentID)

	resp := postForm(t, srv, decidePath(id, approvalID), url.Values{"decision": {"deny"}, "comment": {"not this"}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, govPath(id), resp.Header.Get("Location"))

	var status, outcome string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status, outcome FROM runs WHERE id = ?`, runID).Scan(&status, &outcome))
	assert.Equal(t, "done", status, "a denied run ends")
	assert.Contains(t, outcome, "denied")
	assert.Contains(t, outcome, "not this", "the operator's comment is recorded")

	var denied int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM audit_events WHERE company_id = ? AND event_type = 'approval.denied'`, id).Scan(&denied))
	assert.Equal(t, 1, denied)
}

func TestGovernanceApproveApprovalRedirects(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")
	_, approvalID := seedWaitingApproval(t, db, id, agentID)

	resp := postForm(t, srv, decidePath(id, approvalID), url.Values{"decision": {"approve"}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, govPath(id), resp.Header.Get("Location"))

	var status string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status FROM approvals WHERE id = ?`, approvalID).Scan(&status))
	assert.Equal(t, "approved", status)
}

func TestGovernanceAlreadyDecidedIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")
	_, approvalID := seedWaitingApproval(t, db, id, agentID)

	first := postForm(t, srv, decidePath(id, approvalID), url.Values{"decision": {"deny"}})
	require.Equal(t, http.StatusSeeOther, first.StatusCode)

	second := postForm(t, srv, decidePath(id, approvalID), url.Values{"decision": {"approve"}})
	assert.Equal(t, http.StatusUnprocessableEntity, second.StatusCode)
	assert.Contains(t, body(t, second), "already answered")
}

func TestGovernanceInvalidDecisionIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")
	_, approvalID := seedWaitingApproval(t, db, id, agentID)

	resp := postForm(t, srv, decidePath(id, approvalID), url.Values{"decision": {"maybe"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "decision must be approve or deny")
}

func TestGovernanceSetAgentCap(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")

	resp := postForm(t, srv, agentBudgetPath(id, agentID), url.Values{"cap": {"25.00"}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, govPath(id), resp.Header.Get("Location"))

	stored := budgetCapOf(t, db, "agents", agentID)
	require.True(t, stored.Valid, "the cap is stored in cents")
	assert.EqualValues(t, 2500, stored.Int64)

	var changed int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM audit_events WHERE company_id = ? AND event_type = 'agent.budget_cap_changed'`, id).Scan(&changed))
	assert.Equal(t, 1, changed, "the change is audited")
}

func TestGovernanceSetTaskCap(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	taskID := seedTaskSQL(t, db, id, "Research")

	resp := postForm(t, srv, taskBudgetPath(id, taskID), url.Values{"cap": {"10.00"}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, govPath(id), resp.Header.Get("Location"))

	stored := budgetCapOf(t, db, "tasks", taskID)
	require.True(t, stored.Valid)
	assert.EqualValues(t, 1000, stored.Int64)
}

func TestGovernanceClearCap(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")

	require.Equal(t, http.StatusSeeOther,
		postForm(t, srv, agentBudgetPath(id, agentID), url.Values{"cap": {"5.00"}}).StatusCode)
	require.True(t, budgetCapOf(t, db, "agents", agentID).Valid, "the cap is set")

	resp := postForm(t, srv, agentBudgetPath(id, agentID), url.Values{"cap": {""}})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.False(t, budgetCapOf(t, db, "agents", agentID).Valid, "an empty cap clears it")
}

func TestGovernanceInvalidCapIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := seedAgentSQL(t, db, id, "Aria")

	resp := postForm(t, srv, agentBudgetPath(id, agentID), url.Values{"cap": {"abc"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "must be a decimal")
	assert.False(t, budgetCapOf(t, db, "agents", agentID).Valid, "the cap is unchanged")
}

func TestGovernanceSurfacesBudgetState(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	over := seedAgentSQL(t, db, id, "Over")
	within := seedAgentSQL(t, db, id, "Within")
	uncapped := seedAgentSQL(t, db, id, "Uncapped")

	setCap := func(agentID, capCents int64) {
		_, err := db.ExecContext(t.Context(), `UPDATE agents SET budget_cap_cents = ? WHERE id = ?`, capCents, agentID)
		require.NoError(t, err)
	}
	spendRun := func(agentID, costCents int64) {
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO runs (company_id, agent_id, trigger_kind, status, cost_cents) VALUES (?, ?, ?, 'done', ?)`,
			id, agentID, runner.TriggerHeartbeat, costCents)
		require.NoError(t, err)
	}
	setCap(over, 100)
	spendRun(over, 200)
	setCap(within, 1000)
	spendRun(within, 200)
	spendRun(uncapped, 200)

	html := body(t, get(t, srv, govPath(id)))
	assert.Contains(t, html, `pill--blocked">exhausted`, "the over-cap agent is flagged")
	assert.Contains(t, html, `pill--done">within cap`, "the under-cap agent shows within cap")
	assert.Contains(t, html, `<span class="pill">no cap</span>`, "the uncapped agent shows no cap")
}

func TestGovernanceUnknownCompanyIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	assert.Equal(t, http.StatusNotFound, get(t, srv, govPath(99999)).StatusCode)
}

func TestGovernanceMalformedCompanyIDIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	assert.Equal(t, http.StatusNotFound, get(t, srv, "/companies/abc/governance").StatusCode)
}

func TestGovernanceDecideUnknownApprovalIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Acme", "grow")
	resp := postForm(t, srv, decidePath(id, 99999), url.Values{"decision": {"deny"}})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestGovernanceBudgetUnknownTargetIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Acme", "grow")
	assert.Equal(t, http.StatusNotFound,
		postForm(t, srv, agentBudgetPath(id, 99999), url.Values{"cap": {"1.00"}}).StatusCode)
	assert.Equal(t, http.StatusNotFound,
		postForm(t, srv, taskBudgetPath(id, 99999), url.Values{"cap": {"1.00"}}).StatusCode)
}

func TestGovernanceCrossOriginMutationIsForbidden(t *testing.T) {
	srv := newTestServer(t)
	id := createCompany(t, srv, "Acme", "grow")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+agentBudgetPath(id, 1),
		strings.NewReader(url.Values{"cap": {"1.00"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestGovernanceInvalidTaskCapIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	taskID := seedTaskSQL(t, db, id, "Research")

	resp := postForm(t, srv, taskBudgetPath(id, taskID), url.Values{"cap": {"abc"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "must be a decimal")
	assert.False(t, budgetCapOf(t, db, "tasks", taskID).Valid, "the cap is unchanged")
}

// A store failure on the way to the page is a 500, not a crash: the
// approvals query fails once the table is gone.
func TestGovernancePageFailsWhenStoreIsBroken(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	_, err := db.ExecContext(t.Context(), `DROP TABLE approvals`)
	require.NoError(t, err)

	assert.Equal(t, http.StatusInternalServerError, get(t, srv, govPath(id)).StatusCode)
}

// The org chart's Wake button queues an on-demand wake: the payload marks
// the trigger on-demand so the run the worker later claims is not recorded
// as a heartbeat.
func TestWakeAgentQueuesOnDemandWake(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := agentIDAfterHire(t, srv, db, id, "Wanda", "")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/wake", id, agentID), url.Values{})
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, fmt.Sprintf("/companies/%d/org", id), resp.Header.Get("Location"))

	var kind, payload string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT kind, payload FROM jobs ORDER BY id DESC LIMIT 1`).Scan(&kind, &payload))
	assert.Equal(t, "wake", kind)
	assert.JSONEq(t, fmt.Sprintf(`{"company_id":%d,"agent_id":%d,"trigger_kind":"on_demand"}`, id, agentID), payload)
}

// A cross-origin wake is refused before anything is queued.
func TestWakeAgentRejectsCrossOrigin(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := agentIDAfterHire(t, srv, db, id, "Wanda", "")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+fmt.Sprintf("/companies/%d/org/agents/%d/wake", id, agentID), nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "http://evil.example")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM jobs WHERE kind = 'wake'`).Scan(&count))
	assert.Zero(t, count, "the rejected wake must not be queued")
}

// A store failure on the way to queueing the wake is a 500, not a crash.
func TestWakeAgentStoreFailureIsServerError(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := agentIDAfterHire(t, srv, db, id, "Wanda", "")
	require.NoError(t, db.Close())

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/wake", id, agentID), url.Values{})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

// The task page's assign form shows the task's current assignee: exactly
// one option is selected, and it matches what the database holds.
func TestTaskPagePreselectsAssignee(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")
	agentID := agentIDAfterHire(t, srv, db, id, "Wanda", "")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"Do the thing"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	taskID, err := strconv.ParseInt(strings.TrimPrefix(resp.Header.Get("Location"), fmt.Sprintf("/companies/%d/tasks/", id)), 10, 64)
	require.NoError(t, err)
	page := fmt.Sprintf("/companies/%d/tasks/%d", id, taskID)

	assert.Contains(t, body(t, get(t, srv, page)), `<option value="" selected>— unassigned —</option>`)

	resp = postForm(t, srv, page+"/assign", url.Values{"assignee": {strconv.FormatInt(agentID, 10)}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	after := body(t, get(t, srv, page))
	assert.Contains(t, after, fmt.Sprintf(`<option value="%d" selected>Wanda</option>`, agentID))
	assert.NotContains(t, after, `<option value="" selected>`)

	resp = postForm(t, srv, page+"/assign", url.Values{"assignee": {"operator"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	after = body(t, get(t, srv, page))
	assert.Contains(t, after, `<option value="operator" selected>Operator</option>`)
	assert.NotContains(t, after, fmt.Sprintf(`<option value="%d" selected>`, agentID))
}

// TestTaskPagePreselectsStatus pins the same contract for the status select:
// the option marked selected matches the task's status in the database, so
// submitting the form without touching it cannot silently revert the status.
func TestTaskPagePreselectsStatus(t *testing.T) {
	srv, _ := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "grow")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", id), url.Values{"title": {"Do the thing"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	taskID, err := strconv.ParseInt(strings.TrimPrefix(resp.Header.Get("Location"), fmt.Sprintf("/companies/%d/tasks/", id)), 10, 64)
	require.NoError(t, err)
	page := fmt.Sprintf("/companies/%d/tasks/%d", id, taskID)

	assert.Contains(t, body(t, get(t, srv, page)), `<option value="todo" selected>todo</option>`)

	resp = postForm(t, srv, page+"/status", url.Values{"status": {"in_progress"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	after := body(t, get(t, srv, page))
	assert.Contains(t, after, `<option value="in_progress" selected>in progress</option>`)
	assert.NotContains(t, after, `<option value="todo" selected>`)
}

// clearProviderKeys unsets every provider key env var, so the credential
// marks are deterministic regardless of the developer's environment.
func clearProviderKeys(t *testing.T) {
	t.Helper()
	for _, key := range []string{"GOOGLE_API_KEY", "GEMINI_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "")
	}
}

func TestOrgPageProviderSelects(t *testing.T) {
	clearProviderKeys(t)
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")

	b := body(t, get(t, srv, fmt.Sprintf("/companies/%d/org", id)))
	// The hire form offers the three providers, each marked with its
	// credential state, and the note names those without a key (design D7).
	assert.Contains(t, b, `<option value="gemini">gemini (no API key)</option>`)
	assert.Contains(t, b, `<option value="openai">openai (no API key)</option>`)
	assert.Contains(t, b, `<option value="anthropic">anthropic (no API key)</option>`)
	assert.Contains(t, b, "gemini, openai, anthropic have no API key on this server")
	// The hire form fires the model-field swap on load as well, so the
	// provider's models are listed before the operator touches anything —
	// the same answer the config-edit form gives.
	hire := b[strings.Index(b, "/org/hire"):strings.Index(b, `id="hire-model"`)]
	assert.Contains(t, hire, `hx-trigger="load, change"`)
	// The model fields are htmx swap targets with unique ids (design D4).
	assert.Contains(t, b, `id="hire-model"`)
	assert.Contains(t, b, fmt.Sprintf(`id="model-field-%d"`, aria))
	assert.Contains(t, b, `hx-target="#hire-model"`)
	// The config form fires on load and on change, preselects the agent's
	// provider, and carries the stored model and its provider so the
	// fragment keeps the model selected only while the providers match.
	assert.Contains(t, b, `hx-trigger="load, change"`)
	assert.Contains(t, b, `<option value="anthropic" selected>anthropic (no API key)</option>`)
	assert.Contains(t, b, fmt.Sprintf(`hx-include="#currents-%d"`, aria))
	assert.Contains(t, b, `<input type="hidden" name="current" value="claude-sonnet-4-5">`)
	assert.Contains(t, b, `<input type="hidden" name="current_provider" value="anthropic">`)
	// With scripting off the baseline is a text input with example hints.
	assert.Contains(t, b, `<input type="text" name="model" autocomplete="off" required>`)
}

func TestProviderKeyNote(t *testing.T) {
	assert.Empty(t, providerKeyNote(nil), "no providers: no note")
	assert.Empty(t, providerKeyNote([]runner.ProviderInfo{{Name: "gemini", Configured: true}, {Name: "openai", Configured: true}}), "all configured: no note")
	assert.Equal(t, "openai has no API key on this server: runs using it will fail until the key is set.",
		providerKeyNote([]runner.ProviderInfo{{Name: "gemini", Configured: true}, {Name: "openai"}}))
}

func TestRenderModelFieldFailure(t *testing.T) {
	// A template that errors at execution time must not stream a partial
	// fragment — the swap gets a clean 500 while slog carries the error.
	app := &App{
		modelFieldTmpl: template.Must(template.New("page").Parse(`{{define "modelField"}}{{.Nope.Deeper}}{{end}}`)),
	}
	rec := httptest.NewRecorder()
	app.renderModelField(rec, modelFieldData{})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "internal error\n", rec.Body.String())
}

func TestModelFieldFragmentSuccess(t *testing.T) {
	catalog := &fakeCatalog{models: []string{"claude-sonnet-4-5", "claude-opus-4-6"}}
	db := newTestStore(t)
	srv := newTestServerWithStoreAndCatalog(t, db, events.New(), catalog)
	id := createCompany(t, srv, "Acme", "goal")

	resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=anthropic", id))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	b := body(t, resp)
	assert.Contains(t, b, `<select name="model" required>`)
	assert.Contains(t, b, `<option value="claude-sonnet-4-5">claude-sonnet-4-5</option>`)
	assert.Contains(t, b, `<option value="claude-opus-4-6">claude-opus-4-6</option>`)
	assert.NotContains(t, b, "form__hint", "a loaded list needs no note")
	assert.Equal(t, []string{"anthropic"}, catalog.askedFor)

	// A bad path id answers 404 before the catalog is touched.
	resp = get(t, srv, "/companies/abc/org/model-field?provider=anthropic")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestModelFieldFragmentKeepsCurrentModel(t *testing.T) {
	db := newTestStore(t)

	t.Run("list omits current", func(t *testing.T) {
		srv := newTestServerWithStoreAndCatalog(t, db, events.New(), &fakeCatalog{models: []string{"claude-sonnet-4-5"}})
		id := createCompany(t, srv, "Acme", "goal")
		resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=anthropic&current=claude-opus-4-6&current_provider=anthropic", id))
		b := body(t, resp)
		// The stored model leads the list and stays selected (design D4).
		assert.Contains(t, b, `<option value="claude-opus-4-6" selected>claude-opus-4-6</option>`)
		assert.Less(t, strings.Index(b, "claude-opus-4-6"), strings.Index(b, "claude-sonnet-4-5"))
	})

	t.Run("list contains current", func(t *testing.T) {
		srv := newTestServerWithStoreAndCatalog(t, db, events.New(), &fakeCatalog{models: []string{"claude-sonnet-4-5", "claude-opus-4-6"}})
		id := createCompany(t, srv, "Acme", "goal")
		resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=anthropic&current=claude-opus-4-6&current_provider=anthropic", id))
		b := body(t, resp)
		assert.Contains(t, b, `<option value="claude-opus-4-6" selected>`)
		assert.Equal(t, 1, strings.Count(b, `value="claude-opus-4-6"`), "no duplicate option")
	})

	t.Run("provider switched", func(t *testing.T) {
		srv := newTestServerWithStoreAndCatalog(t, db, events.New(), &fakeCatalog{models: []string{"gpt-5"}})
		id := createCompany(t, srv, "Acme", "goal")
		resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=openai&current=claude-opus-4-6&current_provider=anthropic", id))
		b := body(t, resp)
		// The old provider's model must not ride into the new list: the
		// provider/model pair stays coherent.
		assert.Contains(t, b, `<option value="gpt-5">gpt-5</option>`)
		assert.NotContains(t, b, "claude-opus-4-6")
	})
}

func TestModelFieldFragmentDegradedPaths(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		provider string
		note     string
	}{
		{"fetch failed", errors.New("dial tcp: boom"), "anthropic", "did not answer"},
		{"key missing", runner.ErrKeyMissing, "openai", "openai has no API key"},
		{"key rejected", runner.ErrKeyRejected, "anthropic", "rejected the API key"},
		{"unknown provider", runner.ErrUnknownProvider, "llama", "Unknown provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := &fakeCatalog{err: tc.err}
			db := newTestStore(t)
			srv := newTestServerWithStoreAndCatalog(t, db, events.New(), catalog)
			id := createCompany(t, srv, "Acme", "goal")
			resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=%s", id, tc.provider))
			// The hire form has no current model, so every unavailable
			// path locks the field: a disabled input with the readable
			// note, never a select and never a free-text field (design D4).
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			b := body(t, resp)
			assert.Contains(t, b, `<input type="text" name="model" value="" autocomplete="off" required disabled>`)
			assert.NotContains(t, b, "<select", "a locked field offers no list")
			assert.Contains(t, b, tc.note)
			assert.NotContains(t, b, "boom", "the fetch error itself never reaches the page")
		})
	}
}

func TestModelFieldFragmentEmptyList(t *testing.T) {
	catalog := &fakeCatalog{} // no models, no error
	db := newTestStore(t)
	srv := newTestServerWithStoreAndCatalog(t, db, events.New(), catalog)
	id := createCompany(t, srv, "Acme", "goal")

	resp := get(t, srv, fmt.Sprintf("/companies/%d/org/model-field?provider=gemini&current=gemini-2.5-flash&current_provider=gemini", id))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	b := body(t, resp)
	assert.Contains(t, b, "lists no models")
	// The config-edit exception: the current model stays editable so an
	// unreachable provider cannot block unrelated edits (design D4).
	assert.Contains(t, b, `<input type="text" name="model" value="gemini-2.5-flash" autocomplete="off" required>`)
	assert.NotContains(t, b, "disabled", "the edit form keeps the field editable")
}

// The locked field is a UI affordance, not a security boundary: the hire
// handler's model-required validation is the backstop that answers a
// model-less submission readably and creates no agent.
func TestHireWithoutModelIsRejected(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/hire", id), url.Values{
		"name":         {"Aria"},
		"role_title":   {"research analyst"},
		"capabilities": {"researches topics when a task needs sources"},
		"provider":     {"anthropic"},
		"instructions": {"Verify every claim."},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "model")

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agents`).Scan(&count))
	assert.Equal(t, 0, count, "a model-less hire creates no agent")
}

func TestHireRejectsUnknownProvider(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/hire", id), url.Values{
		"name":         {"Scout"},
		"role_title":   {"research analyst"},
		"capabilities": {"researches topics"},
		"provider":     {"llama"},
		"model":        {"llama-3"},
		"instructions": {"x"},
	})
	// The form-time answer matches the runner's run-time check (design D6):
	// a 422 with a readable message, and nothing stored.
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "unknown provider: choose gemini, openai, or anthropic")
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agents WHERE company_id = ?`, id).Scan(&count))
	assert.Zero(t, count, "no agent created")
}

func TestEditConfigRejectsUnknownProvider(t *testing.T) {
	srv, db := newTestServerWithDB(t)
	id := createCompany(t, srv, "Acme", "goal")
	aria := agentIDAfterHire(t, srv, db, id, "Aria", "")

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/config", id, aria), url.Values{
		"role_title": {"COO"}, "capabilities": {"runs the company"},
		"provider": {"llama"}, "model": {"llama-3"}, "instructions": {"x"},
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body(t, resp), "unknown provider: choose gemini, openai, or anthropic")
	var provider, model string
	require.NoError(t, db.QueryRow(`SELECT provider, model FROM agents WHERE id = ?`, aria).Scan(&provider, &model))
	assert.Equal(t, "anthropic", provider, "the stored config is unchanged")
	assert.Equal(t, "claude-sonnet-4-5", model)
}
