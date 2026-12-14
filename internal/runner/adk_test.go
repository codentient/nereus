package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/store"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// sessionOf reads a session back through the SQL service.
func sessionOf(t *testing.T, db *sql.DB, agentID int64, sessionID string) session.Session {
	t.Helper()
	svc := NewSQLSessions(db)
	got, err := svc.Get(t.Context(), &session.GetRequest{
		AppName: appName, UserID: strconv.FormatInt(agentID, 10), SessionID: sessionID,
	})
	require.NoError(t, err)
	return got.Session
}

// fakeModel is a model.LLM that replays canned responses: text turns,
// tool calls, or a failure. Tests drive the ADK implementation with it,
// so no provider or credential is needed.
type fakeModel struct {
	responses []*model.LLMResponse
	err       error
	calls     int

	// contentsLens records len(req.Contents) per call and firstCallText the
	// text the model saw on its first call, so a test can prove the runner
	// actually handed the conversation to the model.
	contentsLens  []int
	firstCallText string
}

func (f *fakeModel) Name() string                     { return "fake" }
func (f *fakeModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (f *fakeModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		f.calls++
		f.contentsLens = append(f.contentsLens, len(req.Contents))
		if f.calls == 1 {
			for _, ct := range req.Contents {
				if ct == nil {
					continue
				}
				for _, p := range ct.Parts {
					if p != nil {
						f.firstCallText += p.Text
					}
				}
			}
		}
		if f.err != nil {
			yield(nil, f.err)
			return
		}
		if len(f.responses) == 0 {
			yield(nil, errors.New("fake: no more responses"))
			return
		}
		r := f.responses[0]
		f.responses = f.responses[1:]
		yield(r, nil)
	}
}

func textResponse(text string, prompt, completion int32) *model.LLMResponse {
	return &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: text}}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: prompt, CandidatesTokenCount: completion, TotalTokenCount: prompt + completion,
		},
	}
}

func callResponse(name string, args map[string]any) *model.LLMResponse {
	return &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{Name: name, Args: args}},
		}},
	}
}

func newFakeRunner(t *testing.T, responses ...*model.LLMResponse) (*ADK, *sql.DB, *fakeModel, int64, int64) {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	var companyID, agentID int64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO companies (name, goal) VALUES ('Acme', 'a goal') RETURNING id`).Scan(&companyID))
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
		VALUES (?, 'Aria', 'research analyst', 'anthropic', 'claude-sonnet-4-5', 'verify claims')
		RETURNING id`, companyID).Scan(&agentID))

	a := NewADK(db)
	fm := &fakeModel{responses: responses}
	a.newModel = func(context.Context, string, string) (model.LLM, error) { return fm, nil }
	return a, db, fm, companyID, agentID
}

func testSpec(companyID, agentID int64) Spec {
	return Spec{
		CompanyID: companyID, AgentID: agentID, Name: "Aria",
		Instructions: "Verify every claim.", Provider: ProviderGemini,
		Model: "fake", TriggerKind: TriggerOnDemand,
	}
}

func seedTask(t *testing.T, db *sql.DB, companyID int64) *Task {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO tasks (company_id, title, description) VALUES (?, 'Research the market', 'a description')
		RETURNING id`, companyID).Scan(&id))
	return &Task{ID: id, Title: "Research the market", Description: "a description"}
}

func TestRunRecordsStepsUsageAndOutcome(t *testing.T) {
	// A response without tool calls is the final answer: one model call.
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("All done.", 10, 5))

	task := seedTask(t, db, companyID)
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)

	assert.NotEmpty(t, res.SessionID)
	assert.Equal(t, "All done.", res.Outcome, "the outcome is the model's final text")
	assert.Equal(t, Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, res.Usage)
	assert.GreaterOrEqual(t, res.Steps, 1)

	// The run is finalized done with usage recorded exactly as reported.
	var status, outcome, sessionID string
	var prompt, completion, total int
	var missing int
	var ended sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT status, outcome, session_id, usage_prompt_tokens, usage_completion_tokens,
		       usage_total_tokens, usage_missing, ended_at
		FROM runs WHERE id = (SELECT max(id) FROM runs)`).
		Scan(&status, &outcome, &sessionID, &prompt, &completion, &total, &missing, &ended))
	assert.Equal(t, "done", status)
	assert.Equal(t, "All done.", outcome)
	assert.Equal(t, res.SessionID, sessionID)
	assert.Equal(t, 10, prompt)
	assert.Equal(t, 5, completion)
	assert.Equal(t, 15, total)
	assert.Equal(t, 0, missing)
	assert.True(t, ended.Valid)

	// The session persists the conversation for the next resume.
	assert.GreaterOrEqual(t, sessionOf(t, db, agentID, res.SessionID).Events().Len(), 2)
}

func TestRunExecutesBuiltinTools(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t,
		callResponse("post_comment", map[string]any{"body": "progress report"}),
		textResponse("Commented.", 4, 2))

	task := seedTask(t, db, companyID)
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)
	assert.Equal(t, "Commented.", res.Outcome)

	// The tool ran through the task service: the comment exists and is audited.
	var body string
	var author string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT body, author_kind FROM task_comments WHERE task_id = ?`, task.ID).Scan(&body, &author))
	assert.Equal(t, "progress report", body)
	assert.Equal(t, "agent", author)

	// The steps carry the tool call and its result.
	kinds := stepKinds(t, db, res)
	assert.Contains(t, kinds, "tool_call")
	assert.Contains(t, kinds, "tool_result")
	assert.Contains(t, kinds, "model")
}

func TestRunMissingUsageIsFlagged(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t, &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "no metadata here"}}},
	})

	res, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	require.NoError(t, err)
	assert.True(t, res.Usage.Missing, "a provider that reports nothing is flagged, never guessed")
	assert.Zero(t, res.Usage.TotalTokens)

	var missing int
	var prompt, completion, total int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT usage_missing, usage_prompt_tokens, usage_completion_tokens, usage_total_tokens
		FROM runs WHERE id = (SELECT max(id) FROM runs)`).
		Scan(&missing, &prompt, &completion, &total))
	assert.Equal(t, 1, missing)
	assert.Zero(t, prompt)
	assert.Zero(t, completion)
	assert.Zero(t, total)
}

func TestRunResumeContinuesTheSession(t *testing.T) {
	a, db, fm, companyID, agentID := newFakeRunner(t, textResponse("First run.", 5, 2))
	task := seedTask(t, db, companyID)

	first, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)

	// The second run resumes the same session: the conversation carries over.
	fm.responses = []*model.LLMResponse{textResponse("Second run.", 5, 2)}
	spec := testSpec(companyID, agentID)
	spec.SessionID = first.SessionID
	second, err := a.Run(t.Context(), spec, task)
	require.NoError(t, err)
	assert.Equal(t, first.SessionID, second.SessionID)

	var runs int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs`).Scan(&runs))
	assert.Equal(t, 2, runs, "each wake records its own run")

	assert.GreaterOrEqual(t, sessionOf(t, db, agentID, first.SessionID).Events().Len(), 4,
		"both conversations live in one session")
}

func TestRunResumeSameRunContinuesSteps(t *testing.T) {
	// Resuming by RunID keeps the same run record: a crash retry or approval
	// continuation carries the existing run on from its last recorded step
	// with the session context intact, rather than starting a new run.
	a, db, fm, companyID, agentID := newFakeRunner(t, textResponse("First part.", 5, 2))
	task := seedTask(t, db, companyID)

	first, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)
	require.NotZero(t, first.RunID)
	var firstSteps int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM run_steps WHERE run_id = ?`, first.RunID).Scan(&firstSteps))
	require.Positive(t, firstSteps)

	// A crash leaves the run interruptible rather than completed; the
	// retry resumes the same record from its last recorded step.
	_, err = db.ExecContext(t.Context(),
		`UPDATE runs SET status = 'interrupted', ended_at = NULL WHERE id = ?`, first.RunID)
	require.NoError(t, err)

	fm.responses = []*model.LLMResponse{textResponse("Carried on.", 5, 2)}
	spec := testSpec(companyID, agentID)
	spec.RunID = first.RunID
	spec.SessionID = first.SessionID
	second, err := a.Run(t.Context(), spec, task)
	require.NoError(t, err)
	assert.Equal(t, first.RunID, second.RunID, "the same run record is resumed")

	var runs int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs`).Scan(&runs))
	assert.Equal(t, 1, runs, "resuming does not start a new run")

	var totalSteps int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM run_steps WHERE run_id = ?`, first.RunID).Scan(&totalSteps))
	assert.Greater(t, totalSteps, firstSteps, "the resume records steps after the checkpoint")

	assertRunStatus(t, db, "done")
}

// TestRunResumeRejectsFinishedRun covers the resume guard: a run that
// already ended cannot be reopened by a stale continuation job.
func TestRunResumeRejectsFinishedRun(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("First part.", 5, 2))
	task := seedTask(t, db, companyID)

	first, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)

	spec := testSpec(companyID, agentID)
	spec.RunID = first.RunID
	_, err = a.Run(t.Context(), spec, task)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not waiting or interrupted")
}

func TestRunResumeRejectsUnknownRun(t *testing.T) {
	a, _, _, companyID, agentID := newFakeRunner(t)
	spec := testSpec(companyID, agentID)
	spec.RunID = 999999
	_, err := a.Run(t.Context(), spec, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRunResumeRejectsForeignRun(t *testing.T) {
	// A run id belonging to another agent must not be resumed under it.
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("ok", 1, 1))
	task := seedTask(t, db, companyID)
	first, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)

	var otherAgent int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
		VALUES (?, 'Bob', 'engineer', 'anthropic', 'claude-sonnet-4-5', 'x') RETURNING id`,
		companyID).Scan(&otherAgent))

	spec := testSpec(companyID, agentID)
	spec.AgentID = otherAgent
	spec.RunID = first.RunID
	_, err = a.Run(t.Context(), spec, task)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another company or agent")
}

func TestRunUsesSpecMessage(t *testing.T) {
	// An explicit message — an approval decision or a continue prompt — is
	// what the model sees instead of the default task message.
	a, db, fm, companyID, agentID := newFakeRunner(t, textResponse("ok", 1, 1))
	task := seedTask(t, db, companyID)
	spec := testSpec(companyID, agentID)
	spec.Message = "A custom resume decision."
	_, err := a.Run(t.Context(), spec, task)
	require.NoError(t, err)
	assert.Contains(t, fm.firstCallText, "A custom resume decision.",
		"an explicit message is what the model sees")
}

func TestRunProviderErrorFailsTheRun(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t)
	a.newModel = func(context.Context, string, string) (model.LLM, error) {
		return &fakeModel{err: errors.New("provider down")}, nil
	}

	_, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider down")

	var status, outcome string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT status, outcome FROM runs WHERE id = (SELECT max(id) FROM runs)`).
		Scan(&status, &outcome))
	assert.Equal(t, "failed", status)
	assert.Contains(t, outcome, "provider down", "the failure is readable in run history")
}

func TestRunRejectsUnknownResumeSession(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t)
	spec := testSpec(companyID, agentID)
	spec.SessionID = "no-such-session"

	_, err := a.Run(t.Context(), spec, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume session")

	var runs int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs`).Scan(&runs))
	assert.Equal(t, 0, runs, "no run is started for a session that cannot be resumed")
}

func TestRunRejectsBadSpecs(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t)
	task := seedTask(t, db, companyID)
	good := testSpec(companyID, agentID)

	cases := map[string]func(Spec) Spec{
		"no company":   func(s Spec) Spec { s.CompanyID = 0; return s },
		"no agent":     func(s Spec) Spec { s.AgentID = 0; return s },
		"no name":      func(s Spec) Spec { s.Name = ""; return s },
		"user name":    func(s Spec) Spec { s.Name = "user"; return s },
		"bad provider": func(s Spec) Spec { s.Provider = "bogus"; return s },
		"bad trigger":  func(s Spec) Spec { s.TriggerKind = "bogus"; return s },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := a.Run(t.Context(), mutate(good), task)
			assert.Error(t, err)
		})
	}
	// A task without an id is rejected too.
	_, err := a.Run(t.Context(), good, &Task{Title: "no id"})
	assert.Error(t, err)
}

func TestProviderModel(t *testing.T) {
	_, err := providerModel(t.Context(), "bogus", "some-model")
	assert.ErrorContains(t, err, "unknown provider")

	// The real providers construct or fail on missing credentials; either
	// way the switch is wired to the provider's own constructor.
	for _, p := range []string{ProviderGemini, ProviderOpenAI, ProviderAnthropic} {
		assert.NotPanics(t, func() { _, _ = providerModel(t.Context(), p, "some-model") })
	}
}

func TestTaskMessage(t *testing.T) {
	msg := taskMessage(nil)
	require.Len(t, msg.Parts, 1)
	assert.Contains(t, msg.Parts[0].Text, "Review your assigned work")

	msg = taskMessage(&Task{ID: 7, Title: "Research", Description: "deeply"})
	assert.Contains(t, msg.Parts[0].Text, "task 7: Research")
	assert.Contains(t, msg.Parts[0].Text, "deeply")
}

func TestRunSurfacesDatabaseErrors(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("hi", 1, 1))
	_, err := db.ExecContext(t.Context(), `DROP TABLE runs`)
	require.NoError(t, err)

	_, err = a.Run(t.Context(), testSpec(companyID, agentID), nil)
	assert.ErrorContains(t, err, "start run")
}

func stepKinds(t *testing.T, db *sql.DB, res Result) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(),
		`SELECT kind FROM run_steps WHERE run_id = (SELECT max(id) FROM runs) ORDER BY seq`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var kinds []string
	for rows.Next() {
		var k string
		require.NoError(t, rows.Scan(&k))
		kinds = append(kinds, k)
	}
	require.NoError(t, rows.Err())
	return kinds
}

func TestRunHandlesNilAndThoughtParts(t *testing.T) {
	// A response with a nil part, a thought part, and no reported total:
	// the outcome is the visible text, usage sums what was reported, and
	// the step skips the thought.
	resp := &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: []*genai.Part{
			nil, {Text: "thinking hard", Thought: true}, {Text: "answer"},
		}},
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 3, CandidatesTokenCount: 2},
	}
	a, db, _, companyID, agentID := newFakeRunner(t, resp)

	res, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	require.NoError(t, err)
	assert.Equal(t, "answer", res.Outcome)
	assert.Equal(t, Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}, res.Usage,
		"an unreported total sums the reported parts")
	assert.Contains(t, stepKinds(t, db, res), "model")
}

func TestRunOutcomeFallsBackWhenModelSaysNothing(t *testing.T) {
	// A final response with no visible text: the run still completes, and
	// the outcome falls back to a readable word.
	a, db, _, companyID, agentID := newFakeRunner(t, &model.LLMResponse{
		Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: ""}}},
	})
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Outcome)
	assert.Contains(t, stepKinds(t, db, res), "event")
}

func TestRunRecordStepFailureFailsTheRun(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("hi", 1, 1))
	_, err := db.ExecContext(t.Context(), `DROP TABLE run_steps`)
	require.NoError(t, err)

	_, err = a.Run(t.Context(), testSpec(companyID, agentID), nil)
	assert.ErrorContains(t, err, "record step")

	var status string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status FROM runs WHERE id = (SELECT max(id) FROM runs)`).Scan(&status))
	assert.Equal(t, "failed", status)
}

func TestRunCreateSessionFailureSurfaces(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t, textResponse("hi", 1, 1))
	_, err := db.ExecContext(t.Context(), `DROP TABLE adk_sessions`)
	require.NoError(t, err)

	_, err = a.Run(t.Context(), testSpec(companyID, agentID), nil)
	assert.Error(t, err)
}

func TestDescribeEventKinds(t *testing.T) {
	kind, detail, err := describeEvent(&session.Event{Author: "someone"})
	require.NoError(t, err)
	assert.Equal(t, "event", kind)
	assert.Contains(t, detail, "someone")

	kind, detail, err = describeEvent(&session.Event{
		Author: "model",
		LLMResponse: model.LLMResponse{Content: &genai.Content{Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{Name: "post_comment", Args: map[string]any{"body": "x"}}},
		}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "tool_call", kind)
	assert.Contains(t, detail, "post_comment")

	kind, _, err = describeEvent(&session.Event{
		Author: "model",
		LLMResponse: model.LLMResponse{Content: &genai.Content{Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{Name: "post_comment", Response: map[string]any{"status": "posted"}}},
		}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "tool_result", kind)

	kind, detail, err = describeEvent(&session.Event{Author: "user", Content: nil})
	_ = kind
	require.NoError(t, err)
	assert.Equal(t, "event", kind)
	_ = detail
}

func TestEncodeStoredEventTrimsTempKeys(t *testing.T) {
	ev := &session.Event{
		Author: "model",
		Actions: session.EventActions{StateDelta: map[string]any{
			"keep":                         1,
			session.KeyPrefixTemp + "drop": "gone",
		}},
	}
	raw, err := encodeStoredEvent(ev)
	require.NoError(t, err)
	var stored session.Event
	require.NoError(t, json.Unmarshal([]byte(raw), &stored))
	assert.Contains(t, stored.Actions.StateDelta, "keep")
	assert.NotContains(t, stored.Actions.StateDelta, session.KeyPrefixTemp+"drop")
	// The caller's event is untouched.
	assert.Contains(t, ev.Actions.StateDelta, session.KeyPrefixTemp+"drop")
}

func TestRunModelBuildFailureSurfaces(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t)
	a.newModel = func(context.Context, string, string) (model.LLM, error) {
		return nil, errors.New("no credentials")
	}

	_, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	assert.ErrorContains(t, err, "no credentials")

	var runs int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM runs`).Scan(&runs))
	assert.Equal(t, 0, runs, "no run is recorded when the model cannot be built")
}

func TestRunNilModelFailsTheRun(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t)
	a.newModel = func(context.Context, string, string) (model.LLM, error) { return nil, nil }

	_, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	assert.Error(t, err)

	var status string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status FROM runs WHERE id = (SELECT max(id) FROM runs)`).Scan(&status))
	assert.Equal(t, "failed", status, "the run is recorded failed, not left running")
}

func TestLastTextSkipsNilParts(t *testing.T) {
	assert.Equal(t, "", lastText(&session.Event{}))
	assert.Equal(t, "", lastText(&session.Event{
		LLMResponse: model.LLMResponse{Content: &genai.Content{Parts: []*genai.Part{nil}}},
	}))
}

func TestDescribeEventInputKind(t *testing.T) {
	kind, detail, err := describeEvent(&session.Event{
		Author: "user",
		LLMResponse: model.LLMResponse{Content: &genai.Content{Parts: []*genai.Part{
			{Text: "work on task 1"},
		}}},
	})
	require.NoError(t, err)
	assert.Equal(t, "input", kind)
	assert.Equal(t, "work on task 1", detail)
}

func toolCallResponse(name string, args map[string]any) *model.LLMResponse {
	return &model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{Name: name, Args: args}},
	}}}
}

func TestRunExecutesTools(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t,
		toolCallResponse("post_comment", map[string]any{"body": "halfway there"}),
		toolCallResponse("create_subtask", map[string]any{"title": "check sources"}),
		toolCallResponse("request_approval", map[string]any{"question": "spend $5?"}),
		toolCallResponse("record_ledger_entry", map[string]any{
			"kind": "expense", "amount_cents": 500, "description": "api calls",
		}),
		textResponse("All done.", 1, 1))

	task := seedTask(t, db, companyID)
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)
	assert.Equal(t, "All done.", res.Outcome)

	var body string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT body FROM task_comments WHERE task_id = ?`, task.ID).Scan(&body))
	assert.Equal(t, "halfway there", body, "post_comment wrote the comment")

	var title string
	var parent, assignee sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT title, parent_id, assignee_agent_id FROM tasks
		WHERE company_id = ? AND id != ?`, companyID, task.ID).Scan(&title, &parent, &assignee))
	assert.Equal(t, "check sources", title)
	assert.Equal(t, task.ID, parent.Int64, "the subtask hangs under the working task")
	assert.False(t, assignee.Valid, "the subtask is unassigned")

	var question string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT question FROM approvals`).Scan(&question))
	assert.Equal(t, "spend $5?", question)

	var amount int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT amount_cents FROM ledger_entries`).Scan(&amount))
	assert.Equal(t, 500, amount)

	var audit string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT group_concat(event_type, ',') FROM audit_events`).Scan(&audit))
	assert.Contains(t, audit, "approval.requested")
	assert.Contains(t, audit, "ledger.entry")
}

func TestRunToolErrorsReachTheModel(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t,
		toolCallResponse("post_comment", map[string]any{"body": "x"}),
		textResponse("recovered", 1, 1))
	_, err := db.ExecContext(t.Context(), `DROP TABLE task_comments`)
	require.NoError(t, err)

	task := seedTask(t, db, companyID)
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)
	// A failing tool is reported back to the model; the run itself survives.
	assert.Equal(t, "recovered", res.Outcome)
	assertRunStatus(t, db, "done")
}

func TestRunToolWithoutTaskErrors(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t,
		toolCallResponse("post_comment", map[string]any{"body": "x"}),
		textResponse("recovered", 1, 1))

	// Without a task the comment tool refuses, and the model hears about it.
	res, err := a.Run(t.Context(), testSpec(companyID, agentID), nil)
	require.NoError(t, err)
	assert.Equal(t, "recovered", res.Outcome)
	assertRunStatus(t, db, "done")
}

func TestRunToolWriteErrorsReachTheModel(t *testing.T) {
	a, db, _, companyID, agentID := newFakeRunner(t,
		toolCallResponse("create_subtask", map[string]any{"title": "sub"}),
		toolCallResponse("request_approval", map[string]any{"question": "ok?"}),
		toolCallResponse("record_ledger_entry", map[string]any{
			"kind": "expense", "amount_cents": 1, "description": "d",
		}),
		textResponse("recovered", 1, 1))

	task := seedTask(t, db, companyID)
	// The runs table references tasks, so tasks stays; an abort trigger
	// makes subtask creation fail instead.
	_, err := db.ExecContext(t.Context(), `
		CREATE TRIGGER no_subtasks BEFORE INSERT ON tasks
		BEGIN SELECT RAISE(ABORT, 'subtask creation disabled'); END`)
	require.NoError(t, err)
	for _, table := range []string{"approvals", "ledger_entries"} {
		_, err := db.ExecContext(t.Context(), `DROP TABLE `+table)
		require.NoError(t, err)
	}

	res, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)
	assert.Equal(t, "recovered", res.Outcome,
		"every failing tool is reported back; the run still finishes")
	assertRunStatus(t, db, "done")
}

func assertRunStatus(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	var status string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status FROM runs WHERE id = (SELECT max(id) FROM runs)`).Scan(&status))
	assert.Equal(t, want, status)
}

func TestRunHandsTheConversationToTheModel(t *testing.T) {
	// Regression: the runner reads the session object it was handed and never
	// reloads it, so an AppendEvent that only writes the database would leave
	// the model with an empty conversation. The first model call must carry the
	// user's task message.
	a, db, fm, companyID, agentID := newFakeRunner(t, textResponse("ok", 1, 1))
	task := seedTask(t, db, companyID)

	_, err := a.Run(t.Context(), testSpec(companyID, agentID), task)
	require.NoError(t, err)

	require.NotEmpty(t, fm.contentsLens, "the model was called")
	assert.GreaterOrEqual(t, fm.contentsLens[0], 1, "the first model call carries a conversation")
	assert.Contains(t, fm.firstCallText, task.Title, "the model sees the task it was woken for")
}
