package web

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/codentient/nereus/internal/company"
	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/orgchart"
	"github.com/codentient/nereus/internal/runner"
	"github.com/codentient/nereus/internal/runtime"
	"github.com/codentient/nereus/internal/tasks"
)

// scriptedModel is a test model.LLM: it answers with the queued responses
// in order, one per call, so a test can script a whole agent conversation.
type scriptedModel struct {
	mu        sync.Mutex
	responses []*model.LLMResponse
	calls     int
}

func (m *scriptedModel) Name() string                     { return "scripted" }
func (m *scriptedModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *scriptedModel) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.calls++
		if len(m.responses) == 0 {
			yield(nil, errors.New("scripted: no more responses"))
			return
		}
		r := m.responses[0]
		m.responses = m.responses[1:]
		yield(r, nil)
	}
}

func modelText(text string) *model.LLMResponse {
	return &model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: text}}}}
}

func modelCall(name string, args map[string]any) *model.LLMResponse {
	return &model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{Name: name, Args: args}},
	}}}
}

// TestEndToEndCompanyLoop pins the whole product loop at the HTTP level:
// company, hires, task, wake, approval park, operator decision, resume,
// done — with a scripted model in place of a provider, a real jobs worker
// claiming the runs, and a live SSE stream watching the whole way.
func TestEndToEndCompanyLoop(t *testing.T) {
	db := newTestStore(t)
	bus := events.New()
	script := &scriptedModel{responses: []*model.LLMResponse{
		modelCall("request_approval", map[string]any{
			"question":        "May I post the digest?",
			"proposed_action": "post the digest as a comment",
		}),
		modelText("Waiting for the operator's decision."),
		modelCall("post_comment", map[string]any{"body": "The digest is posted."}),
		modelText("Done."),
	}}
	adk := runner.NewADKWithModel(db, func(context.Context, string, string) (model.LLM, error) {
		return script, nil
	})
	rt := runtime.New(db, jobs.New(db), adk, runtime.WithEvents(bus))
	eng := jobs.New(db)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	require.NoError(t, eng.Start(ctx, rt.HandleJob))

	app, err := New(Templates, db, company.NewService(db), orgchart.NewService(db),
		tasks.NewService(db), rt, &fakeCatalog{}, bus)
	require.NoError(t, err)
	mux := http.NewServeMux()
	app.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	cid := createCompany(t, srv, "Acme", "Run the loop end to end")
	ada := agentIDAfterHire(t, srv, db, cid, "Ada", "")
	aria := agentIDAfterHire(t, srv, db, cid, "Aria", strconv.FormatInt(ada, 10))

	// The SSE stream records every live event the loop emits.
	var (
		mu    sync.Mutex
		kinds []string
	)
	streamCtx, stopStream := context.WithCancel(t.Context())
	defer stopStream()
	sseReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet,
		srv.URL+fmt.Sprintf("/companies/%d/events?view=org", cid), nil)
	require.NoError(t, err)
	sseResp, err := srv.Client().Do(sseReq)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sseResp.Body.Close() })
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "event: ") {
				mu.Lock()
				kinds = append(kinds, strings.TrimPrefix(line, "event: "))
				mu.Unlock()
			}
		}
	}()

	resp := postForm(t, srv, fmt.Sprintf("/companies/%d/tasks", cid), url.Values{
		"title":    {"Post the weekly digest"},
		"assignee": {strconv.FormatInt(aria, 10)},
	})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/org/agents/%d/wake", cid, aria), url.Values{})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	// The run asks for approval and parks; the decision resumes it.
	runID := waitForRunStatus(t, db, "waiting_approval")
	var approvalID int64
	require.NoError(t, db.QueryRow(`SELECT id FROM approvals WHERE run_id = ?`, runID).Scan(&approvalID))
	resp = postForm(t, srv, fmt.Sprintf("/companies/%d/approvals/%d/decide", cid, approvalID),
		url.Values{"decision": {"approve"}, "comment": {"Approved."}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	waitForRunStatus(t, db, "done")

	// The agent's comment landed on the task.
	var body string
	require.NoError(t, db.QueryRow(`SELECT body FROM task_comments WHERE author_agent_id = ?`, aria).Scan(&body))
	assert.Equal(t, "The digest is posted.", body)

	// The audit trail carries the round trip with the right actors.
	rows, err := db.Query(`SELECT event_type, actor_kind FROM audit_events WHERE company_id = ? ORDER BY id`, cid)
	require.NoError(t, err)
	type ev struct{ kind, actor string }
	var trail []ev
	for rows.Next() {
		var e ev
		require.NoError(t, rows.Scan(&e.kind, &e.actor))
		trail = append(trail, e)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, trail, ev{"approval.requested", "agent"})
	assert.Contains(t, trail, ev{"approval.decided", "operator"})
	assert.Contains(t, trail, ev{"task.comment_added", "agent"})

	// The live stream saw the run, task, and approval areas change.
	mu.Lock()
	got := append([]string(nil), kinds...)
	mu.Unlock()
	for _, want := range []string{string(events.KindRun), string(events.KindTask), string(events.KindApproval)} {
		assert.Contains(t, got, want, "SSE stream should carry %q events", want)
	}
	assert.GreaterOrEqual(t, script.calls, 3, "the scripted conversation ran to completion")
}

// waitForRunStatus polls the newest run until it holds the wanted status.
func waitForRunStatus(t *testing.T, db *sql.DB, want string) int64 {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var id int64
		var status string
		err := db.QueryRow(`SELECT id, status FROM runs ORDER BY id DESC LIMIT 1`).Scan(&id, &status)
		if errors.Is(err, sql.ErrNoRows) {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		require.NoError(t, err)
		if status == want {
			return id
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("run never reached status %q", want)
	return 0
}
