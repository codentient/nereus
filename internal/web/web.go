// Package web renders Nereus's operator surface: server-rendered HTML with
// live updates over SSE (design D5). Every page is a full document or an
// htmx fragment; no user-written JavaScript ships. Every mutation is a real
// form POST, and mutations reject cross-origin requests: a browser always
// sends Origin on a cross-site POST, and the value must name a host this
// server is really reachable at — loopback or the interface the connection
// landed on — so a mismatch means CSRF or DNS rebinding. The Host header
// is never trusted: the client sets it.
package web

import (
	"bytes"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codentient/nereus/internal/audit"
	"github.com/codentient/nereus/internal/company"
	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/runtime"
	"github.com/codentient/nereus/internal/tasks"
)

// Templates is the embedded template tree; exported so callers (and tests)
// can hand it to New.
//
//go:embed templates/*.html
var Templates embed.FS

//go:embed static
var staticFS embed.FS

// staticRoot is the embedded static tree served under /static/. The literal
// prefix cannot fail to resolve; the blank ignore is deliberate.
var staticRoot, _ = fs.Sub(staticFS, "static")

// companyCookie names the cookie that carries the active company id.
const companyCookie = "nereus_company"

// PageData is what every page template receives.
type PageData struct {
	// Title names the page in the document title.
	Title string
	// Companies feeds the switcher, in display order.
	Companies []company.Company
	// ActiveCompanyID marks the current company in the switcher.
	ActiveCompanyID int64
	// LiveSrc is the SSE source URL for this page's view; empty means the
	// page does not subscribe to live updates (the board and the forms
	// that precede a company).
	LiveSrc string
}

// CompanyPageData is the company page's view model: the company, its
// ledger, and its totals.
type CompanyPageData struct {
	PageData
	Company    company.Company
	Entries    []company.LedgerEntry
	Balance    company.Balance
	EntryError string
}

// CompanyFormPageData is the create-company form's view model. Name and
// Goal echo back what was submitted when validation fails.
type CompanyFormPageData struct {
	PageData
	Name  string
	Goal  string
	Error string
}

// OrgPageData is the org chart page's view model: the company, its
// reporting tree, its member list, the supported providers with their
// credential state, and a hire error to show back on the form.
type OrgPageData struct {
	PageData
	Company   company.Company
	Tree      []*orgNodeView
	Members   []orgchart.Agent
	Providers []runner.ProviderInfo
	HireError string
}

// orgNodeView is one node of the rendered tree, with the manager choices
// for its reassign form and the provider choices for its config form
// precomputed.
type orgNodeView struct {
	orgchart.Agent
	Children  []*orgNodeView
	Options   []orgchart.Agent
	Providers []runner.ProviderInfo
}

// TasksPageData is the task board's view model: the company, the task
// forest, the parent and assignee choices for the create form, and a
// create error to show back on it.
type TasksPageData struct {
	PageData
	Company     company.Company
	Board       []*taskNodeView
	Parents     []tasks.Task
	Members     []orgchart.Agent
	CreateError string
}

// taskNodeView is one task on the rendered board, with its subtasks
// nested under it and its assignee label precomputed.
type taskNodeView struct {
	tasks.Task
	AssigneeLabel string
	Children      []*taskNodeView
}

// TaskPageData is the task detail's view model: the task, its why-chain,
// its direct subtasks, its comment thread, the assignee choices for its
// forms, a pending subtask decision, and a mutation error to show.
type TaskPageData struct {
	PageData
	Company     company.Company
	Task        tasks.Task
	Why         []tasks.Task
	Subtasks    []tasks.Task
	Comments    []tasks.Comment
	Members     []orgchart.Agent
	NeedsChoice []tasks.Task
	TaskError   string
}

// AttentionPageData is the needs-attention view's model: the flagged and
// unassigned tasks of one company, and the member list their assignees
// resolve against.
type AttentionPageData struct {
	PageData
	Company company.Company
	Tasks   []tasks.Task
	Members []orgchart.Agent
}

// GovernancePageData is the governance view's model: what waits on the
// operator (pending approvals), the decisions already recorded, the
// spending position of every agent and task, and the budget skips that
// make the exhausted state visible. DecideError and CapError are shown
// back on the page when a decision or a cap change was rejected.
type GovernancePageData struct {
	PageData
	Company     company.Company
	Pending     []runtime.Approval
	Decided     []runtime.Approval
	Agents      []runtime.AgentBudget
	Tasks       []runtime.TaskBudget
	Skipped     []runtime.SkippedRun
	DecideError string
	CapError    string
}

// AuditPageData is the audit view's model: the company, the filtered
// trail, the event types offered as filter choices, and the current
// filter selections echoed back into the form.
type AuditPageData struct {
	PageData
	Company     company.Company
	Entries     []auditEntryView
	EventTypes  []string
	TypeFilter  string
	ActorFilter string
}

// auditEntryView is one trail row with its actor's label precomputed.
type auditEntryView struct {
	audit.Entry
	ActorLabel string
}

// pages lists the page templates: each is parsed together with the shared
// layout, so every page defines its own "content" without collisions.
var pages = []string{"home", "new_company", "company", "org", "tasks", "task", "attention", "governance", "audit"}

// App renders the operator UI from embedded templates and static assets.
// The database backs the trail reads the audit view needs, and the bus is
// the change feed: mutations announce themselves on it and the SSE endpoint
// streams it to the browser (design D5).
type App struct {
	tmpl           map[string]*template.Template
	modelFieldTmpl *template.Template
	db             *sql.DB
	bus            *events.Bus
	svc            *company.Service
	org            *orgchart.Service
	tks            *tasks.Service
	rt             *runtime.Service
	catalog        runner.ModelCatalog
}

// New parses the templates in fsys and binds the app to the database, the
// company, org, task, and runtime capabilities, the model catalog, and the
// change bus.
func New(fsys fs.FS, db *sql.DB, svc *company.Service, org *orgchart.Service, tks *tasks.Service, rt *runtime.Service, catalog runner.ModelCatalog, bus *events.Bus) (*App, error) {
	funcs := template.FuncMap{
		"money":            money,
		"managerName":      managerName,
		"assignee":         assigneeLabel,
		"assigneeSelected": assigneeSelected,
		"capLabel":         capLabel,
		"capInput":         capInput,
		"providerKeyNote":  providerKeyNote,
	}
	tmpl := make(map[string]*template.Template, len(pages))
	for _, name := range pages {
		t, err := template.New("").Funcs(funcs).ParseFS(fsys, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse templates: %w", err)
		}
		tmpl[name] = t
	}
	// The model-field fragment swaps into a form without a layout, so it
	// is parsed standalone (design D4).
	modelFieldTmpl, err := template.New("").Funcs(funcs).ParseFS(fsys, "templates/model_field.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	return &App{tmpl: tmpl, modelFieldTmpl: modelFieldTmpl, db: db, bus: bus, svc: svc, org: org, tks: tks, rt: rt, catalog: catalog}, nil
}

// assigneeSelected reports whether an assignee option matches the task's
// current agent assignee; the template turns that into the selected
// attribute with an {{if}}, which html/template renders as a bare attribute.
func assigneeSelected(cur *int64, want int64) bool {
	return cur != nil && *cur == want
}

// providerKeyNote names the providers this server holds no API key for,
// for the note under the provider selects; empty when every provider is
// configured. The wording is static (design D7): it works without
// scripting, and no fetch error ever reaches the page.
func providerKeyNote(providers []runner.ProviderInfo) string {
	var missing []string
	for _, p := range providers {
		if !p.Configured {
			missing = append(missing, p.Name)
		}
	}
	switch len(missing) {
	case 0:
		return ""
	case 1:
		return missing[0] + " has no API key on this server: runs using it will fail until the key is set."
	default:
		return strings.Join(missing, ", ") + " have no API key on this server: runs using them will fail until the key is set."
	}
}

// managerName renders an agent's manager as a name, or an em dash for the
// top of the tree.
func managerName(id *int64, members []orgchart.Agent) string {
	if id == nil {
		return "—"
	}
	for _, m := range members {
		if m.ID == *id {
			return m.Name
		}
	}
	return "?"
}

// money formats integer cents as a decimal amount, exact to the cent.
func money(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// Mount registers the web routes on mux: the board at /, the company
// pages, and the embedded static tree at /static/.
func (a *App) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", a.home)
	mux.HandleFunc("GET /companies/new", a.newCompanyForm)
	mux.HandleFunc("POST /companies", a.limitBody(a.createCompany))
	mux.HandleFunc("GET /companies/{id}", a.companyPage)
	mux.HandleFunc("POST /companies/{id}/ledger", a.limitBody(a.recordEntry))
	mux.HandleFunc("GET /companies/{id}/org", a.orgPage)
	mux.HandleFunc("POST /companies/{id}/org/hire", a.limitBody(a.hireAgent))
	mux.HandleFunc("POST /companies/{id}/org/agents/{agent}/config", a.limitBody(a.editAgentConfig))
	mux.HandleFunc("POST /companies/{id}/org/agents/{agent}/manager", a.limitBody(a.reassignAgent))
	mux.HandleFunc("POST /companies/{id}/org/agents/{agent}/terminate", a.limitBody(a.terminateAgent))
	mux.HandleFunc("POST /companies/{id}/org/agents/{agent}/wake", a.limitBody(a.wakeAgent))
	mux.HandleFunc("GET /companies/{id}/org/model-field", a.modelField)
	mux.HandleFunc("GET /companies/{id}/tasks", a.tasksPage)
	mux.HandleFunc("POST /companies/{id}/tasks", a.limitBody(a.createTask))
	mux.HandleFunc("GET /companies/{id}/tasks/attention", a.attentionPage)
	mux.HandleFunc("GET /companies/{id}/tasks/{task}", a.taskPage)
	mux.HandleFunc("POST /companies/{id}/tasks/{task}/status", a.limitBody(a.setStatus))
	mux.HandleFunc("POST /companies/{id}/tasks/{task}/assign", a.limitBody(a.assignTask))
	mux.HandleFunc("POST /companies/{id}/tasks/{task}/comments", a.limitBody(a.commentTask))
	mux.HandleFunc("GET /companies/{id}/governance", a.governancePage)
	mux.HandleFunc("GET /companies/{id}/audit", a.auditPage)
	mux.HandleFunc("GET /companies/{id}/events", a.eventsPage)
	mux.HandleFunc("POST /companies/{id}/approvals/{approval}/decide", a.limitBody(a.decideApproval))
	mux.HandleFunc("POST /companies/{id}/org/agents/{agent}/budget", a.limitBody(a.setAgentBudget))
	mux.HandleFunc("POST /companies/{id}/tasks/{task}/budget", a.limitBody(a.setTaskBudget))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticRoot)))
}

// home renders the board: the company list, or the empty state.
func (a *App) home(w http.ResponseWriter, r *http.Request) {
	companies, err := a.svc.List(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.renderPage(w, r, http.StatusOK, "home", PageData{
		Title:           "Board",
		Companies:       companies,
		ActiveCompanyID: a.activeCompanyID(r),
	})
}

// newCompanyForm renders the create-company form.
func (a *App) newCompanyForm(w http.ResponseWriter, r *http.Request) {
	a.renderPage(w, r, http.StatusOK, "new_company", CompanyFormPageData{
		PageData: a.pageData(r, "Create a company"),
	})
}

// createCompany handles the create-company form: validation errors render
// the form again with a readable message; success redirects to the new
// company page.
func (a *App) createCompany(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	name, goal := r.FormValue("name"), r.FormValue("goal")
	c, err := a.svc.Create(r.Context(), name, goal)
	var ve *company.ValidationError
	switch {
	case errors.As(err, &ve):
		a.renderPage(w, r, http.StatusUnprocessableEntity, "new_company", CompanyFormPageData{
			PageData: a.pageData(r, "Create a company"),
			Name:     name,
			Goal:     goal,
			Error:    ve.Msg,
		})
	case err != nil:
		a.serverError(w, err)
	default:
		a.announce(c.ID, events.KindCompany)
		http.Redirect(w, r, "/companies/"+strconv.FormatInt(c.ID, 10), http.StatusSeeOther)
	}
}

// companyPage renders one company: its goal, ledger totals, entries, and
// the record-entry form. Visiting it makes it the active company.
func (a *App) companyPage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	a.renderCompanyPage(w, r, http.StatusOK, id, "")
}

// recordEntry handles the ledger form: bad input renders the company page
// again with a readable message; success redirects back to it.
func (a *App) recordEntry(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	kind := company.Kind(strings.TrimSpace(r.FormValue("kind")))
	amountCents, err := parseAmount(r.FormValue("amount"))
	if err != nil {
		// A malformed amount is operator-fixable: show it on the form.
		a.renderCompanyPage(w, r, http.StatusUnprocessableEntity, id, err.Error())
		return
	}
	_, err = a.svc.RecordEntry(r.Context(), id, kind, amountCents, r.FormValue("description"))
	var ve *company.ValidationError
	switch {
	case err == nil:
		a.announce(id, events.KindLedger)
		http.Redirect(w, r, "/companies/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	case errors.Is(err, company.ErrNotFound):
		http.NotFound(w, r)
	case errors.As(err, &ve):
		a.renderCompanyPage(w, r, http.StatusUnprocessableEntity, id, ve.Msg)
	default:
		a.serverError(w, err)
	}
}

// renderCompanyPage loads a company's page data and renders it; visiting
// it makes the company active. entryErr is shown on the ledger form when
// an entry was rejected.
func (a *App) renderCompanyPage(w http.ResponseWriter, r *http.Request, status int, companyID int64, entryErr string) {
	c, err := a.svc.Get(r.Context(), companyID)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	entries, err := a.svc.Entries(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	balance, err := a.svc.Balance(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, companyID)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = companyID
	data.Title = c.Name
	data.LiveSrc = liveSrc(companyID, "company", "")
	a.renderPage(w, r, status, "company", CompanyPageData{
		PageData:   data,
		Company:    *c,
		Entries:    entries,
		Balance:    balance,
		EntryError: entryErr,
	})
}

// orgPage renders the org chart: the reporting tree, the member list, and
// the hire form.
func (a *App) orgPage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	a.renderOrgPage(w, r, http.StatusOK, id, "")
}

// validateProvider rejects a provider the runner does not support, so the
// form-time answer matches the runner's run-time check (design D6). The
// message is static: an unsupported value is not echoed back.
func validateProvider(name string) error {
	for _, p := range runner.KnownProviders() {
		if p.Name == name {
			return nil
		}
	}
	return &orgchart.ValidationError{Msg: "unknown provider: choose gemini, openai, or anthropic"}
}

// hireAgent handles the hire form: validation errors render the org page
// again with a readable message; success redirects back to it.
func (a *App) hireAgent(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	managerID, err := formManagerID(r)
	if err != nil {
		a.renderOrgPage(w, r, http.StatusUnprocessableEntity, id, err.Error())
		return
	}
	if err := validateProvider(r.FormValue("provider")); err != nil {
		a.afterOrgMutation(w, r, id, err)
		return
	}
	_, err = a.org.Hire(r.Context(), id, r.FormValue("name"), managerID, orgchart.Config{
		RoleTitle:    r.FormValue("role_title"),
		Capabilities: r.FormValue("capabilities"),
		Provider:     r.FormValue("provider"),
		Model:        r.FormValue("model"),
		Instructions: r.FormValue("instructions"),
	})
	a.afterOrgMutation(w, r, id, err)
}

// editAgentConfig applies an edited configuration to an agent.
func (a *App) editAgentConfig(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, agentID, ok := a.pathCompanyAndParamID(w, r, "agent")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if err := validateProvider(r.FormValue("provider")); err != nil {
		a.afterOrgMutation(w, r, id, err)
		return
	}
	_, err := a.org.EditConfig(r.Context(), id, agentID, orgchart.Config{
		RoleTitle:    r.FormValue("role_title"),
		Capabilities: r.FormValue("capabilities"),
		Provider:     r.FormValue("provider"),
		Model:        r.FormValue("model"),
		Instructions: r.FormValue("instructions"),
	})
	a.afterOrgMutation(w, r, id, err)
}

// modelFieldData is the view model of the model-field fragment: the
// provider asked for, the models to offer, the agent's current model to
// keep selected, and the note for the unavailable paths (design D4).
type modelFieldData struct {
	Provider string
	Models   []string
	Current  string
	Note     string
}

// modelField renders the model-field fragment for the selected provider:
// a select of the provider's models when the list is available. When the
// list is unavailable the field is locked — disabled on the hire form,
// which has nothing to offer, with a readable note explaining why; on the
// config-edit form an enabled input keeps the agent's current model so an
// unreachable provider cannot block unrelated edits (design D4). It always
// answers 200: htmx does not swap error statuses. The fetch error itself
// stays in the log; the page only carries static wording (design D8).
func (a *App) modelField(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.pathCompanyID(w, r); !ok {
		return
	}
	provider := r.URL.Query().Get("provider")
	current := r.URL.Query().Get("current")
	// The stored model belongs to the provider the form was built for:
	// when the operator switches providers, the old model must not ride
	// into the new list — a provider/model pair has to stay coherent.
	if current != "" && r.URL.Query().Get("current_provider") != provider {
		current = ""
	}
	data := modelFieldData{Provider: provider, Current: current}
	models, err := a.catalog.Models(r.Context(), provider)
	switch {
	case errors.Is(err, runner.ErrUnknownProvider):
		data.Note = "Unknown provider: choose gemini, openai, or anthropic."
	case errors.Is(err, runner.ErrKeyMissing):
		data.Note = provider + " has no API key on this server: set it and restart to see its models."
	case errors.Is(err, runner.ErrKeyRejected):
		data.Note = provider + " rejected the API key: check it, restart, and reload to see its models."
	case err != nil:
		// The catalog logged this fetch failure once when it happened; a
		// cached error must not add a log line per request.
		data.Note = provider + " did not answer: model selection stays locked until the provider answers."
	case len(models) == 0:
		data.Note = provider + " lists no models: model selection stays locked."
	default:
		data.Models = models
	}
	// The current model stays selectable even when the fetched list does
	// not contain it (design D4).
	if len(data.Models) > 0 && data.Current != "" && !slices.Contains(data.Models, data.Current) {
		data.Models = append([]string{data.Current}, data.Models...)
	}
	a.renderModelField(w, data)
}

// renderModelField writes the model-field fragment: a swap target, not a
// page, so no layout and always a usable 200.
func (a *App) renderModelField(w http.ResponseWriter, data modelFieldData) {
	var buf bytes.Buffer
	if err := a.modelFieldTmpl.ExecuteTemplate(&buf, "modelField", data); err != nil {
		slog.Error("render model field", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// reassignAgent moves an agent under a new manager, or to the top when
// the choice is empty.
func (a *App) reassignAgent(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, agentID, ok := a.pathCompanyAndParamID(w, r, "agent")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	managerID, err := formManagerID(r)
	if err != nil {
		a.renderOrgPage(w, r, http.StatusUnprocessableEntity, id, err.Error())
		return
	}
	a.afterOrgMutation(w, r, id, a.org.SetManager(r.Context(), id, agentID, managerID))
}

// terminateAgent removes an agent from the active chart.
func (a *App) terminateAgent(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, agentID, ok := a.pathCompanyAndParamID(w, r, "agent")
	if !ok {
		return
	}
	a.afterOrgMutation(w, r, id, a.org.Terminate(r.Context(), id, agentID))
}

// wakeAgent queues an on-demand wake for one agent: a worker claims the
// wake job and the agent runs its assigned work, the run recorded as
// on-demand. The run settles on its own timeline; the operator returns to
// the org chart either way.
func (a *App) wakeAgent(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, agentID, ok := a.pathCompanyAndParamID(w, r, "agent")
	if !ok {
		return
	}
	err := a.rt.Submit(r.Context(), runtime.Wake{
		CompanyID:   id,
		AgentID:     agentID,
		TriggerKind: runner.TriggerOnDemand,
	})
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/companies/%d/org", id), http.StatusSeeOther)
}

// renderOrgPage loads a company's org chart and renders it; visiting it
// makes the company active. hireErr is shown on the hire form when a hire
// was rejected.
func (a *App) renderOrgPage(w http.ResponseWriter, r *http.Request, status int, companyID int64, hireErr string) {
	c, err := a.svc.Get(r.Context(), companyID)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	tree, err := a.org.Tree(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	members, err := a.org.Members(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, companyID)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = companyID
	data.Title = c.Name
	data.LiveSrc = liveSrc(companyID, "org", "")
	providers := runner.KnownProviders()
	a.renderPage(w, r, status, "org", OrgPageData{
		PageData:  data,
		Company:   *c,
		Tree:      orgTree(tree, members, providers),
		Members:   members,
		Providers: providers,
		HireError: hireErr,
	})
}

// afterOrgMutation finishes an org mutation: validation errors come back
// on the org page, missing ids answer 404, success redirects to it.
func (a *App) afterOrgMutation(w http.ResponseWriter, r *http.Request, companyID int64, err error) {
	var ve *orgchart.ValidationError
	switch {
	case err == nil:
		a.announce(companyID, events.KindOrg)
		http.Redirect(w, r, "/companies/"+strconv.FormatInt(companyID, 10)+"/org", http.StatusSeeOther)
	case errors.Is(err, orgchart.ErrNotFound):
		http.NotFound(w, r)
	case errors.As(err, &ve):
		a.renderOrgPage(w, r, http.StatusUnprocessableEntity, companyID, ve.Msg)
	default:
		a.serverError(w, err)
	}
}

// orgTree converts the domain forest into the rendered view, attaching
// each node's manager choices and the provider choices its config form
// renders.
func orgTree(nodes []*orgchart.Node, members []orgchart.Agent, providers []runner.ProviderInfo) []*orgNodeView {
	out := make([]*orgNodeView, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, orgNodeViewOf(n, members, providers))
	}
	return out
}

func orgNodeViewOf(n *orgchart.Node, members []orgchart.Agent, providers []runner.ProviderInfo) *orgNodeView {
	v := &orgNodeView{Agent: n.Agent, Options: managerOptions(members, n.Agent.ID), Providers: providers}
	for _, c := range n.Children {
		v.Children = append(v.Children, orgNodeViewOf(c, members, providers))
	}
	return v
}

// managerOptions lists the agents that may manage self: every member
// except the agent itself.
func managerOptions(members []orgchart.Agent, self int64) []orgchart.Agent {
	var out []orgchart.Agent
	for _, m := range members {
		if m.ID != self {
			out = append(out, m)
		}
	}
	return out
}

// tasksPage renders the task board: the forest and the create form.
func (a *App) tasksPage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	a.renderTasksPage(w, r, http.StatusOK, id, "")
}

// createTask handles the create form: validation errors render the board
// again with a readable message; success redirects to the new task.
func (a *App) createTask(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	parentID, err := formOptionalID(r, "parent_id", "parent must be a valid task")
	if err != nil {
		a.renderTasksPage(w, r, http.StatusUnprocessableEntity, id, err.Error())
		return
	}
	asg, err := formAssignee(r)
	if err != nil {
		a.renderTasksPage(w, r, http.StatusUnprocessableEntity, id, err.Error())
		return
	}
	tk, err := a.tks.Create(r.Context(), id, parentID, r.FormValue("title"), r.FormValue("description"), audit.Operator, nil, asg)
	switch {
	case err == nil:
		http.Redirect(w, r, taskPath(id, tk.ID), http.StatusSeeOther)
	case errors.Is(err, tasks.ErrNotFound):
		http.NotFound(w, r)
	default:
		var ve *tasks.ValidationError
		if errors.As(err, &ve) {
			a.renderTasksPage(w, r, http.StatusUnprocessableEntity, id, ve.Msg)
			return
		}
		a.serverError(w, err)
	}
}

// attentionPage renders the needs-attention view: flagged and unassigned
// work, so nothing waits unseen.
func (a *App) attentionPage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	c, err := a.svc.Get(r.Context(), id)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	tasks, err := a.tks.Attention(r.Context(), id)
	if err != nil {
		a.serverError(w, err)
		return
	}
	members, err := a.org.Members(r.Context(), id)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, id)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = id
	data.Title = c.Name
	data.LiveSrc = liveSrc(id, "attention", "")
	a.renderPage(w, r, http.StatusOK, "attention", AttentionPageData{
		PageData: data,
		Company:  *c,
		Tasks:    tasks,
		Members:  members,
	})
}

// taskPage renders one task: its why-chain, subtasks, thread, and forms.
func (a *App) taskPage(w http.ResponseWriter, r *http.Request) {
	id, taskID, ok := a.pathCompanyAndParamID(w, r, "task")
	if !ok {
		return
	}
	a.renderTaskPage(w, r, http.StatusOK, id, taskID, "", nil)
}

// setStatus moves a task through its lifecycle. Cancelling a task with
// active subtasks answers with the choice to make; the operator's choice
// then applies to exactly the listed subtasks.
func (a *App) setStatus(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, taskID, ok := a.pathCompanyAndParamID(w, r, "task")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	subtasks, err := formSubtaskChoice(r)
	if err != nil {
		a.renderTaskPage(w, r, http.StatusUnprocessableEntity, id, taskID, err.Error(), nil)
		return
	}
	err = a.tks.SetStatus(r.Context(), id, taskID, tasks.Status(r.FormValue("status")), subtasks)
	a.afterTaskMutation(w, r, id, taskID, err)
}

// assignTask assigns or reassigns the task; an empty choice unassigns.
func (a *App) assignTask(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, taskID, ok := a.pathCompanyAndParamID(w, r, "task")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	asg, err := formAssignee(r)
	if err != nil {
		a.renderTaskPage(w, r, http.StatusUnprocessableEntity, id, taskID, err.Error(), nil)
		return
	}
	a.afterTaskMutation(w, r, id, taskID, a.tks.Assign(r.Context(), id, taskID, asg))
}

// commentTask posts one operator comment to the task's thread. Agents
// comment through the runtime, not this form.
func (a *App) commentTask(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, taskID, ok := a.pathCompanyAndParamID(w, r, "task")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	_, err := a.tks.AddComment(r.Context(), id, taskID, audit.Operator, nil, r.FormValue("body"))
	a.afterTaskMutation(w, r, id, taskID, err)
}

// renderTasksPage loads a company's board and renders it; visiting it
// makes the company active. createErr is shown on the create form when a
// task was rejected.
func (a *App) renderTasksPage(w http.ResponseWriter, r *http.Request, status int, companyID int64, createErr string) {
	c, err := a.svc.Get(r.Context(), companyID)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	board, err := a.tks.Board(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	parents, err := a.tks.All(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	members, err := a.org.Members(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, companyID)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = companyID
	data.Title = c.Name
	data.LiveSrc = liveSrc(companyID, "tasks", "")
	a.renderPage(w, r, status, "tasks", TasksPageData{
		PageData:    data,
		Company:     *c,
		Board:       taskTree(board, members),
		Parents:     parents,
		Members:     members,
		CreateError: createErr,
	})
}

// renderTaskPage loads one task's detail and renders it; visiting it
// makes the company active. taskErr is shown when a mutation was
// rejected; needsChoice carries the pending subtask decision.
func (a *App) renderTaskPage(w http.ResponseWriter, r *http.Request, status int, companyID, taskID int64, taskErr string, needsChoice []tasks.Task) {
	c, err := a.svc.Get(r.Context(), companyID)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	tk, err := a.tks.Get(r.Context(), companyID, taskID)
	if errors.Is(err, tasks.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	why, err := a.tks.WhyChain(r.Context(), companyID, taskID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	subtasks, err := a.tks.Children(r.Context(), companyID, taskID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	comments, err := a.tks.Comments(r.Context(), companyID, taskID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	members, err := a.org.Members(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, companyID)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = companyID
	data.Title = c.Name
	data.LiveSrc = liveSrc(companyID, "task", "task="+strconv.FormatInt(taskID, 10))
	a.renderPage(w, r, status, "task", TaskPageData{
		PageData:    data,
		Company:     *c,
		Task:        *tk,
		Why:         why,
		Subtasks:    subtasks,
		Comments:    comments,
		Members:     members,
		NeedsChoice: needsChoice,
		TaskError:   taskErr,
	})
}

// afterTaskMutation finishes a task mutation: validation errors come back
// on the task page, a pending subtask choice with the choice to make,
// missing ids answer 404, success redirects to the task.
func (a *App) afterTaskMutation(w http.ResponseWriter, r *http.Request, companyID, taskID int64, err error) {
	var ve *tasks.ValidationError
	var choice *tasks.NeedsSubtaskChoiceError
	switch {
	case err == nil:
		a.announce(companyID, events.KindTask)
		http.Redirect(w, r, taskPath(companyID, taskID), http.StatusSeeOther)
	case errors.Is(err, tasks.ErrNotFound):
		http.NotFound(w, r)
	case errors.As(err, &choice):
		a.renderTaskPage(w, r, http.StatusUnprocessableEntity, companyID, taskID, choice.Error(), choice.Subtasks)
	case errors.As(err, &ve):
		a.renderTaskPage(w, r, http.StatusUnprocessableEntity, companyID, taskID, ve.Msg, nil)
	default:
		a.serverError(w, err)
	}
}

// taskTree converts the domain forest into the rendered view, labeling
// each node's assignee.
func taskTree(nodes []*tasks.Node, members []orgchart.Agent) []*taskNodeView {
	out := make([]*taskNodeView, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, taskNodeViewOf(n, members))
	}
	return out
}

func taskNodeViewOf(n *tasks.Node, members []orgchart.Agent) *taskNodeView {
	v := &taskNodeView{Task: n.Task, AssigneeLabel: assigneeLabel(n.Task.AssigneeAgent, n.Task.Operator, members)}
	for _, c := range n.Children {
		v.Children = append(v.Children, taskNodeViewOf(c, members))
	}
	return v
}

// assigneeLabel renders who a task is worked by: the operator, an agent
// name, or an em dash for nobody.
func assigneeLabel(agentID *int64, operator bool, members []orgchart.Agent) string {
	if operator {
		return "Operator"
	}
	if agentID == nil {
		return "—"
	}
	for _, m := range members {
		if m.ID == *agentID {
			return m.Name
		}
	}
	return "?"
}

// taskPath builds a task's detail URL.
func taskPath(companyID, taskID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) + "/tasks/" + strconv.FormatInt(taskID, 10)
}

// formOptionalID reads an optional id choice from a form field: empty
// means none, anything else must be a positive integer.
func formOptionalID(r *http.Request, field, msg string) (*int64, error) {
	v := strings.TrimSpace(r.FormValue(field))
	if v == "" {
		return nil, nil
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("%s", msg)
	}
	return &id, nil
}

// formManagerID reads the optional manager choice: empty means the top of
// the tree.
func formManagerID(r *http.Request) (*int64, error) {
	return formOptionalID(r, "manager_id", "manager must be a valid agent")
}

// formAssignee reads the assignee choice: empty means unassigned,
// "operator" means the human, anything else is an agent id.
func formAssignee(r *http.Request) (*tasks.Assignee, error) {
	switch v := strings.TrimSpace(r.FormValue("assignee")); v {
	case "":
		return nil, nil
	case "operator":
		return &tasks.Assignee{Operator: true}, nil
	default:
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("assignee must be an agent or the operator")
		}
		return &tasks.Assignee{AgentID: &id}, nil
	}
}

// formSubtaskChoice reads the cancel-with-subtasks decision: absent means
// no decision yet, "keep" leaves the subtasks be, "cancel" applies to
// exactly the listed subtask ids.
func formSubtaskChoice(r *http.Request) ([]int64, error) {
	switch r.FormValue("subtask_choice") {
	case "":
		return nil, nil
	case "keep":
		return []int64{}, nil
	case "cancel":
	default:
		return nil, fmt.Errorf("subtask choice must be cancel or keep")
	}
	var ids []int64
	for _, v := range r.Form["subtask_ids"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("subtask ids must be valid")
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("cancelling the subtasks needs their ids")
	}
	return ids, nil
}

// renderPage writes one page with its status. An htmx request (the HX-Request
// header) receives just the "content" fragment, so live swaps and htmx
// re-fetches replace the page body without the surrounding layout; a plain
// navigation gets the full page. The template renders fully into a buffer
// first: a failure mid-template must not stream a truncated page as if it
// were complete.
func (a *App) renderPage(w http.ResponseWriter, r *http.Request, status int, page string, data any) {
	tmpl := "page"
	if r.Header.Get("HX-Request") == "true" {
		tmpl = "content"
	}
	var buf bytes.Buffer
	if err := a.tmpl[page].ExecuteTemplate(&buf, tmpl, data); err != nil {
		slog.Error("render page", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// serverError reports a store failure: the operator cannot fix it from the
// form, so it gets a 500 and the log.
func (a *App) serverError(w http.ResponseWriter, err error) {
	slog.Error("request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// pageData builds the shell data shared by every page.
func (a *App) pageData(r *http.Request, title string) PageData {
	companies, err := a.svc.List(r.Context())
	if err != nil {
		// The shell is best-effort: a switcher failure must not take the
		// page down with it.
		slog.Error("list companies for shell", "err", err)
	}
	return PageData{
		Title:           title,
		Companies:       companies,
		ActiveCompanyID: a.activeCompanyID(r),
	}
}

// activeCompanyID reads the active company from the cookie; 0 means none.
func (a *App) activeCompanyID(r *http.Request) int64 {
	c, err := r.Cookie(companyCookie)
	if err != nil {
		return 0
	}
	id, err := strconv.ParseInt(c.Value, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// setActiveCompany remembers the active company for later requests.
func setActiveCompany(w http.ResponseWriter, id int64) {
	http.SetCookie(w, &http.Cookie{
		Name:     companyCookie,
		Value:    strconv.FormatInt(id, 10),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// pathCompanyID parses the {id} route parameter, 404ing on anything that
// is not a positive integer.
func (a *App) pathCompanyID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return 0, false
	}
	return id, true
}

// pathCompanyAndParamID parses the {id} and a second {key} route
// parameter, 404ing on anything that is not a positive integer.
func (a *App) pathCompanyAndParamID(w http.ResponseWriter, r *http.Request, key string) (int64, int64, bool) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return 0, 0, false
	}
	other, err := strconv.ParseInt(r.PathValue(key), 10, 64)
	if err != nil || other <= 0 {
		http.NotFound(w, r)
		return 0, 0, false
	}
	return id, other, true
}

// maxBodyBytes caps how much of a request body a mutation may read: a form
// has no business being megabytes, and ParseForm would otherwise buffer
// whatever a client sends.
const maxBodyBytes = 1 << 20

// limitBody caps the request body so a handler can never buffer an
// unbounded POST; over the cap the form parse fails and the mutation is
// rejected.
func (a *App) limitBody(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next(w, r)
	}
}

// sameOrigin guards mutations. A browser sends Origin on every POST; the
// value must name a host this server is really reachable at: a loopback
// name, or the interface the connection landed on (what a wildcard bind
// answers on). Comparing against the request's own Host header would not
// stop DNS rebinding — the attacker's domain is the Host it flips — so the
// header is ignored. Origin-less requests (curl, the test harness) are the
// local operator's own; Nereus has no authentication, so that gap is
// inherent and documented rather than guarded.
func (a *App) sameOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return a.rejectOrigin(w, origin)
	}
	host := u.Hostname()
	if slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, host) {
		return true
	}
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && addr != nil {
		if local, _, err := net.SplitHostPort(addr.String()); err == nil && host == local {
			return true
		}
	}
	return a.rejectOrigin(w, origin)
}

// rejectOrigin answers the cross-origin rejection the guard exists for.
func (a *App) rejectOrigin(w http.ResponseWriter, origin string) bool {
	slog.Warn("rejecting cross-origin mutation", "origin", origin)
	http.Error(w, "cross-origin request rejected", http.StatusForbidden)
	return false
}

// amountPattern matches a non-negative decimal with at most two fractional
// digits: the shape of money a human types.
var amountPattern = regexp.MustCompile(`^\d+(\.\d{1,2})?$`)

// parseAmount converts a decimal money string ("12.50") to integer cents.
// Floats never touch the ledger: the schema stores exact cents.
func parseAmount(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if !amountPattern.MatchString(s) {
		return 0, fmt.Errorf("amount %q must be a positive decimal like 12.50", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > (math.MaxInt64-100)/100 {
		return 0, fmt.Errorf("amount %q is out of range", s)
	}
	cents := w * 100
	if frac != "" {
		// The pattern guarantees one or two digits, so the parse cannot
		// fail; only the one-digit case needs scaling.
		f, _ := strconv.ParseInt(frac, 10, 64)
		if len(frac) == 1 {
			f *= 10
		}
		cents += f
	}
	if cents == 0 {
		return 0, errors.New("amount must be positive")
	}
	return cents, nil
}

// skippedRunLimit bounds the governance page's "recently skipped" list.
const skippedRunLimit = 20

// governancePage renders the governance surface: what waits on the
// operator, the spending caps of agents and tasks, and the exhausted
// state those caps produce.
func (a *App) governancePage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	a.renderGovernancePage(w, r, http.StatusOK, id, "", "")
}

// decideApproval records the operator's answer to a pending approval: a
// denial ends the waiting run, an approval queues its continuation. The
// operator lands back on the governance page either way.
func (a *App) decideApproval(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, approvalID, ok := a.pathCompanyAndParamID(w, r, "approval")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	var decision runtime.Decision
	switch strings.TrimSpace(r.FormValue("decision")) {
	case "approve":
		decision = runtime.DecisionApprove
	case "deny":
		decision = runtime.DecisionDeny
	default:
		a.renderGovernancePage(w, r, http.StatusUnprocessableEntity, id,
			"decision must be approve or deny", "")
		return
	}
	err := a.rt.DecideApproval(r.Context(), id, approvalID, decision, strings.TrimSpace(r.FormValue("comment")))
	switch {
	case err == nil:
		http.Redirect(w, r, governancePath(id), http.StatusSeeOther)
	case errors.Is(err, runtime.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, runtime.ErrAlreadyDecided):
		a.renderGovernancePage(w, r, http.StatusUnprocessableEntity, id,
			"that approval was already answered", "")
	default:
		a.serverError(w, err)
	}
}

// setAgentBudget sets or clears an agent's spending cap: an empty field
// clears it, a decimal amount sets it. The operator lands back on the
// governance page.
func (a *App) setAgentBudget(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, agentID, ok := a.pathCompanyAndParamID(w, r, "agent")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	cap, err := parseCap(r.FormValue("cap"))
	if err != nil {
		a.renderGovernancePage(w, r, http.StatusUnprocessableEntity, id, "", err.Error())
		return
	}
	a.afterBudgetMutation(w, r, id, a.org.SetBudgetCap(r.Context(), id, agentID, cap))
}

// setTaskBudget sets or clears a task's spending cap, on the
// setAgentBudget pattern.
func (a *App) setTaskBudget(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, taskID, ok := a.pathCompanyAndParamID(w, r, "task")
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	cap, err := parseCap(r.FormValue("cap"))
	if err != nil {
		a.renderGovernancePage(w, r, http.StatusUnprocessableEntity, id, "", err.Error())
		return
	}
	a.afterBudgetMutation(w, r, id, a.tks.SetBudgetCap(r.Context(), id, taskID, cap))
}

// afterBudgetMutation finishes a cap change: a validation error comes
// back on the governance page, missing ids answer 404, success redirects
// to it.
func (a *App) afterBudgetMutation(w http.ResponseWriter, r *http.Request, companyID int64, err error) {
	var ove *orgchart.ValidationError
	var tve *tasks.ValidationError
	switch {
	case err == nil:
		// A cap change lands in the audit trail and moves the governance
		// view's spending positions; the trail kind is what changed.
		a.announce(companyID, events.KindAudit)
		http.Redirect(w, r, governancePath(companyID), http.StatusSeeOther)
	case errors.Is(err, orgchart.ErrNotFound), errors.Is(err, tasks.ErrNotFound):
		http.NotFound(w, r)
	case errors.As(err, &ove), errors.As(err, &tve):
		a.renderGovernancePage(w, r, http.StatusUnprocessableEntity, companyID, "", err.Error())
	default:
		a.serverError(w, err)
	}
}

// renderGovernancePage loads a company's governance data and renders it;
// visiting it makes the company active. decideErr and capErr are shown
// back on the page when a decision or a cap change was rejected.
func (a *App) renderGovernancePage(w http.ResponseWriter, r *http.Request, status int, companyID int64, decideErr, capErr string) {
	c, err := a.svc.Get(r.Context(), companyID)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	approvals, err := a.rt.Approvals(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	agents, err := a.rt.AgentBudgets(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	taskBudgets, err := a.rt.TaskBudgets(r.Context(), companyID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	skipped, err := a.rt.SkippedRuns(r.Context(), companyID, skippedRunLimit)
	if err != nil {
		a.serverError(w, err)
		return
	}
	var pending, decided []runtime.Approval
	for _, ap := range approvals {
		if ap.Status == "pending" {
			pending = append(pending, ap)
		} else {
			decided = append(decided, ap)
		}
	}
	setActiveCompany(w, companyID)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = companyID
	data.Title = "Governance"
	data.LiveSrc = liveSrc(companyID, "governance", "")
	a.renderPage(w, r, status, "governance", GovernancePageData{
		PageData:    data,
		Company:     *c,
		Pending:     pending,
		Decided:     decided,
		Agents:      agents,
		Tasks:       taskBudgets,
		Skipped:     skipped,
		DecideError: decideErr,
		CapError:    capErr,
	})
}

// governancePath builds the governance page URL.
func governancePath(companyID int64) string {
	return "/companies/" + strconv.FormatInt(companyID, 10) + "/governance"
}

// auditPage renders the company's audit trail, newest first, narrowed by
// the ?event_type= and ?actor= query filters. The SSE endpoint renders
// fragments through the same handler, so everything it needs comes off the
// request.
func (a *App) auditPage(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	c, err := a.svc.Get(r.Context(), id)
	if errors.Is(err, company.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	q := r.URL.Query()
	f := audit.Filter{EventType: strings.TrimSpace(q.Get("event_type"))}
	actorFilter := ""
	switch actor := strings.TrimSpace(q.Get("actor")); actor {
	case string(audit.Operator):
		f.ActorKind = audit.Operator
		actorFilter = actor
	case string(audit.Agent):
		f.ActorKind = audit.Agent
		actorFilter = actor
	}
	entries, err := audit.Recent(r.Context(), a.db, id, f)
	if err != nil {
		a.serverError(w, err)
		return
	}
	eventTypes, err := audit.EventTypes(r.Context(), a.db, id)
	if err != nil {
		a.serverError(w, err)
		return
	}
	members, err := a.org.Members(r.Context(), id)
	if err != nil {
		a.serverError(w, err)
		return
	}
	setActiveCompany(w, id)
	data := a.pageData(r, c.Name)
	data.ActiveCompanyID = id
	data.Title = "Audit"
	data.LiveSrc = liveSrc(id, "audit", r.URL.RawQuery)
	views := make([]auditEntryView, 0, len(entries))
	for _, e := range entries {
		views = append(views, auditEntryView{Entry: e, ActorLabel: auditActorLabel(e, members)})
	}
	a.renderPage(w, r, http.StatusOK, "audit", AuditPageData{
		PageData:    data,
		Company:     *c,
		Entries:     views,
		EventTypes:  eventTypes,
		TypeFilter:  f.EventType,
		ActorFilter: actorFilter,
	})
}

// auditActorLabel names who acted: the agent by name when the chart still
// knows it, else by id; operator events say operator.
func auditActorLabel(e audit.Entry, members []orgchart.Agent) string {
	if e.ActorKind == audit.Agent && e.ActorAgentID != nil {
		for _, m := range members {
			if m.ID == *e.ActorAgentID {
				return m.Name
			}
		}
		return "agent #" + strconv.FormatInt(*e.ActorAgentID, 10)
	}
	return "operator"
}

// announce records committed changes on the change bus so connected
// browsers swap in fresh fragments (design D5). It runs only after the
// mutation's transaction has committed: the feed must never announce a
// change that is not in the database.
func (a *App) announce(companyID int64, kinds ...events.Kind) {
	for _, k := range kinds {
		a.bus.Publish(events.Event{CompanyID: companyID, Kind: k})
	}
}

// liveSrc builds the SSE source URL for one view: the change feed the
// browser subscribes to, tagged with the view so the server streams
// fragments of the page the operator is actually looking at. query
// carries the page's own filters when it has any (the audit view's).
func liveSrc(companyID int64, view, query string) string {
	src := "/companies/" + strconv.FormatInt(companyID, 10) + "/events?view=" + view
	if query != "" {
		src += "&" + query
	}
	return src
}

// heartbeatInterval is how often the events stream writes a comment
// frame: it keeps idle connections alive and lets the server notice a
// client that disappeared between changes.
const heartbeatInterval = 15 * time.Second

// eventsPage streams a company's change feed as server-sent events
// (design D5). The htmx SSE extension holds this connection open; for
// every announced change it renders the fragment of the view the client
// named (?view=, plus ?task= for a task detail) and sends it as the
// event data, so the browser swaps in current content without a reload.
func (a *App) eventsPage(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(w, r) {
		return
	}
	id, ok := a.pathCompanyID(w, r)
	if !ok {
		return
	}
	if _, err := a.svc.Get(r.Context(), id); err != nil {
		if errors.Is(err, company.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		a.serverError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		// Every real net/http server flushes; anything else is a
		// misconfiguration worth a loud failure.
		a.serverError(w, errors.New("response writer cannot flush"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	feed, cancel := a.bus.Subscribe(id)
	defer cancel()
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case e, open := <-feed:
			if !open {
				return
			}
			fragment, ok := a.eventFragment(r, id)
			if !ok {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Kind, sseData(fragment)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// eventFragment renders the view the SSE connection named as a fragment:
// the page handlers themselves do the rendering, so a streamed fragment
// is exactly what a plain request of that view returns, minus the layout.
// A view the server cannot render (unknown, or a task id that is missing
// or gone) yields false and the event is skipped — the next change
// resynchronizes the page.
func (a *App) eventFragment(r *http.Request, companyID int64) (string, bool) {
	fr := r.Clone(r.Context())
	fr.Header.Set("HX-Request", "true")
	var mw memResponseWriter
	switch fr.URL.Query().Get("view") {
	case "tasks":
		a.renderTasksPage(&mw, fr, http.StatusOK, companyID, "")
	case "task":
		taskID, err := strconv.ParseInt(fr.URL.Query().Get("task"), 10, 64)
		if err != nil || taskID <= 0 {
			return "", false
		}
		a.renderTaskPage(&mw, fr, http.StatusOK, companyID, taskID, "", nil)
	case "company":
		a.renderCompanyPage(&mw, fr, http.StatusOK, companyID, "")
	case "org":
		a.renderOrgPage(&mw, fr, http.StatusOK, companyID, "")
	case "governance":
		a.renderGovernancePage(&mw, fr, http.StatusOK, companyID, "", "")
	case "attention":
		a.attentionPage(&mw, fr)
	case "audit":
		a.auditPage(&mw, fr)
	default:
		return "", false
	}
	if mw.status != http.StatusOK {
		return "", false
	}
	return mw.buf.String(), true
}

// sseData frames HTML for an SSE data field: the protocol splits multi-
// line data on newlines, and a carriage return terminates a line too, so
// CR and CRLF are normalized to LF before every line after the first
// carries its own "data: " prefix and the client joins them back.
func sseData(html string) string {
	normalized := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(html)
	return strings.ReplaceAll(normalized, "\n", "\ndata: ")
}

// memResponseWriter buffers a rendered fragment for the SSE stream. The
// render path needs only headers (discarded — the SSE response owns
// them), a body, and the status the handler set.
type memResponseWriter struct {
	h      http.Header
	buf    bytes.Buffer
	status int
}

func (m *memResponseWriter) Header() http.Header {
	if m.h == nil {
		m.h = http.Header{}
	}
	return m.h
}

func (m *memResponseWriter) Write(p []byte) (int, error) { return m.buf.Write(p) }

func (m *memResponseWriter) WriteHeader(status int) { m.status = status }

// parseCap reads a budget cap entered as a decimal amount: empty clears
// the cap (nil, never exhausted), and a non-negative decimal sets it.
// Unlike the ledger amount, zero is allowed — it blocks all further
// spend — and empty is a valid "no cap".
func parseCap(s string) (*int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if !amountPattern.MatchString(s) {
		return nil, fmt.Errorf("budget cap %q must be a decimal like 12.50, or empty for no cap", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > (math.MaxInt64-100)/100 {
		return nil, fmt.Errorf("budget cap %q is out of range", s)
	}
	cents := w * 100
	if frac != "" {
		// The pattern guarantees one or two digits, so the parse cannot
		// fail; only the one-digit case needs scaling.
		f, _ := strconv.ParseInt(frac, 10, 64)
		if len(frac) == 1 {
			f *= 10
		}
		cents += f
	}
	return &cents, nil
}

// capLabel renders a budget cap for the governance view: "no cap" when
// unset, else the amount in the ledger's format.
func capLabel(cents *int64) string {
	if cents == nil {
		return "no cap"
	}
	return money(*cents)
}

// capInput renders a budget cap as a form field value: empty when unset,
// else the decimal amount the cap form expects, so the field shows what
// is set and an operator editing it never clears it by accident.
func capInput(cents *int64) string {
	if cents == nil {
		return ""
	}
	return money(*cents)
}
