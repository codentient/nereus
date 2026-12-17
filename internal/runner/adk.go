package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/codentient/nereus/internal/tasks"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/anthropicmodel"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/model/openaimodel"
	adkrunner "google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// Trigger kinds a wake can be recorded with.
const (
	TriggerHeartbeat = "heartbeat"
	TriggerOnDemand  = "on_demand"
)

// ADK is the in-process Runner implementation (design D1): it builds an
// ADK agent per wake, drives it with the built-in tools, persists the
// conversation session, and records the run, its steps, and the usage the
// provider reported.
type ADK struct {
	db       *sql.DB
	sessions session.Service
	tasks    *tasks.Service
	// newModel builds the model for a provider; tests swap in a fake.
	newModel func(ctx context.Context, provider, modelName string) (model.LLM, error)
}

// NewADK builds the in-process runner over the database.
func NewADK(db *sql.DB) *ADK {
	return &ADK{
		db:       db,
		sessions: NewSQLSessions(db),
		tasks:    tasks.NewService(db),
		newModel: providerModel,
	}
}

// NewADKWithModel builds the in-process runner with a model factory seam:
// tests swap in a fake model instead of a provider client.
func NewADKWithModel(db *sql.DB, newModel func(ctx context.Context, provider, modelName string) (model.LLM, error)) *ADK {
	a := NewADK(db)
	a.newModel = newModel
	return a
}

// providerModel builds the ADK model for a provider. Each provider
// resolves its own credentials from the environment (GOOGLE_API_KEY,
// OPENAI_API_KEY, ANTHROPIC_API_KEY) when the config leaves them empty.
func providerModel(ctx context.Context, provider, modelName string) (model.LLM, error) {
	switch provider {
	case ProviderGemini:
		return gemini.NewModel(ctx, modelName, &genai.ClientConfig{})
	case ProviderOpenAI:
		return openaimodel.NewModel(ctx, modelName, &openaimodel.ClientConfig{})
	case ProviderAnthropic:
		return anthropicmodel.NewModel(ctx, modelName, anthropicmodel.ClientConfig{})
	default:
		return nil, fmt.Errorf("runner: unknown provider %q", provider)
	}
}

// Run executes one agent wake: it starts the run record, builds the agent
// with the built-in tools, drives the conversation, and records every
// event as a step. The run is finalized 'done' with the outcome, session,
// and usage; on error it is finalized 'failed' with the readable reason,
// per the run-history spec. A crash mid-run is not an error return: the
// run stays 'running' and the startup reaper marks it interrupted.
func (a *ADK) Run(ctx context.Context, spec Spec, task *Task) (Result, error) {
	if err := validateSpec(spec, task); err != nil {
		return Result{}, err
	}
	m, err := a.newModel(ctx, spec.Provider, spec.Model)
	if err != nil {
		return Result{}, fmt.Errorf("runner: model %s/%s: %w", spec.Provider, spec.Model, err)
	}
	userID := strconv.FormatInt(spec.AgentID, 10)
	sessID, err := a.ensureSession(ctx, userID, spec.SessionID)
	if err != nil {
		return Result{}, err
	}
	var taskID *int64
	if task != nil {
		taskID = &task.ID
	}
	// A resume (RunID set) continues the same run record: a crash retry or
	// an approval continuation re-opens the run for writing and picks the
	// step sequence up after the last recorded step. A new wake starts one.
	var runID int64
	if spec.RunID != 0 {
		runID, err = a.resumeRun(ctx, spec)
	} else {
		runID, err = a.startRun(ctx, spec, taskID)
	}
	if err != nil {
		return Result{}, err
	}
	tools, err := (&toolContext{
		db: a.db, tasks: a.tasks,
		companyID: spec.CompanyID, agentID: spec.AgentID,
		runID:  runID,
		taskID: deref(taskID),
	}).tools()
	if err != nil {
		a.failRun(ctx, runID, err)
		return Result{}, err
	}
	ag, err := llmagent.New(llmagent.Config{
		Name:        spec.Name,
		Model:       m,
		Description: fmt.Sprintf("AI employee %s", spec.Name),
		Instruction: spec.Instructions,
		Tools:       tools,
	})
	if err != nil {
		werr := fmt.Errorf("runner: build agent: %w", err)
		a.failRun(ctx, runID, werr)
		return Result{}, werr
	}
	r, err := adkrunner.New(adkrunner.Config{AppName: appName, Agent: ag, SessionService: a.sessions})
	if err != nil {
		werr := fmt.Errorf("runner: new runner: %w", err)
		a.failRun(ctx, runID, werr)
		return Result{}, werr
	}

	rec := &runRecorder{db: a.db, runID: runID}
	if spec.RunID != 0 {
		if err := rec.resumeSeq(ctx); err != nil {
			a.failRun(ctx, runID, err)
			return Result{}, err
		}
	}
	usage := Usage{Missing: true}
	outcome := ""
	for ev, err := range r.Run(ctx, userID, sessID, userContent(spec, task), agent.RunConfig{}) {
		if err != nil {
			werr := fmt.Errorf("runner: run %d: %w", runID, err)
			a.failRun(ctx, runID, werr)
			return Result{}, werr
		}
		if err := rec.record(ctx, ev); err != nil {
			a.failRun(ctx, runID, err)
			return Result{}, err
		}
		usage.accumulate(ev)
		if t := lastText(ev); t != "" {
			outcome = t
		}
	}
	if outcome == "" {
		outcome = "completed"
	}
	if err := a.doneRun(ctx, runID, sessID, outcome, usage); err != nil {
		return Result{}, err
	}
	return Result{RunID: runID, SessionID: sessID, Outcome: outcome, Usage: usage, Steps: rec.seq}, nil
}

// resumeRun re-opens an existing run for writing: it verifies the run
// belongs to this company and agent, then flips it back to running —
// guarded on the statuses a resume may legally continue from, so a stale
// job cannot resurrect a run that already ended.
func (a *ADK) resumeRun(ctx context.Context, spec Spec) (int64, error) {
	var companyID, agentID int64
	err := a.db.QueryRowContext(ctx,
		`SELECT company_id, agent_id FROM runs WHERE id = ?`, spec.RunID).Scan(&companyID, &agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("runner: resume run %d: not found", spec.RunID)
		}
		return 0, fmt.Errorf("runner: resume run %d: %w", spec.RunID, err)
	}
	if companyID != spec.CompanyID || agentID != spec.AgentID {
		return 0, fmt.Errorf("runner: resume run %d: belongs to another company or agent", spec.RunID)
	}
	res, err := a.db.ExecContext(ctx,
		`UPDATE runs SET status = 'running', ended_at = NULL
		 WHERE id = ? AND status IN ('waiting_approval', 'interrupted')`, spec.RunID)
	if err != nil {
		return 0, fmt.Errorf("runner: resume run %d: %w", spec.RunID, err)
	}
	resumed, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("runner: resume run %d: %w", spec.RunID, err)
	}
	if resumed == 0 {
		return 0, fmt.Errorf("runner: resume run %d: not waiting or interrupted", spec.RunID)
	}
	return spec.RunID, nil
}

// ensureSession resolves the session to run in: an existing one is
// verified, an empty ID creates a new session.
func (a *ADK) ensureSession(ctx context.Context, userID, sessionID string) (string, error) {
	if sessionID != "" {
		if _, err := a.sessions.Get(ctx, &session.GetRequest{
			AppName: appName, UserID: userID, SessionID: sessionID, ExcludeEvents: true,
		}); err != nil {
			return "", fmt.Errorf("runner: resume session %s: %w", sessionID, err)
		}
		return sessionID, nil
	}
	created, err := a.sessions.Create(ctx, &session.CreateRequest{AppName: appName, UserID: userID})
	if err != nil {
		return "", fmt.Errorf("runner: create session: %w", err)
	}
	return created.Session.ID(), nil
}

func (a *ADK) startRun(ctx context.Context, spec Spec, taskID *int64) (int64, error) {
	res, err := a.db.ExecContext(ctx, `
		INSERT INTO runs (company_id, agent_id, task_id, trigger_kind) VALUES (?, ?, ?, ?)`,
		spec.CompanyID, spec.AgentID, taskID, spec.TriggerKind)
	if err != nil {
		return 0, fmt.Errorf("runner: start run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("runner: start run: %w", err)
	}
	return id, nil
}

// failRun records a readable failure reason on the run.
func (a *ADK) failRun(ctx context.Context, runID int64, reason error) {
	_, _ = a.db.ExecContext(ctx, `
		UPDATE runs SET status = 'failed', outcome = ?, ended_at = datetime('now') WHERE id = ?`,
		reason.Error(), runID)
}

// doneRun finalizes a successful run with its outcome, session, and the
// usage exactly as the provider reported it.
func (a *ADK) doneRun(ctx context.Context, runID int64, sessID, outcome string, usage Usage) error {
	missing := 0
	if usage.Missing {
		missing = 1
	}
	_, err := a.db.ExecContext(ctx, `
		UPDATE runs SET status = 'done', outcome = ?, session_id = ?,
			usage_prompt_tokens = ?, usage_completion_tokens = ?, usage_total_tokens = ?,
			usage_missing = ?, ended_at = datetime('now')
		WHERE id = ?`,
		outcome, sessID, usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, missing, runID)
	if err != nil {
		return fmt.Errorf("runner: finish run %d: %w", runID, err)
	}
	return nil
}

// validateSpec rejects a spec the runtime should never hand over.
func validateSpec(spec Spec, task *Task) error {
	if spec.CompanyID <= 0 || spec.AgentID <= 0 {
		return fmt.Errorf("runner: spec needs company and agent ids, got %d/%d", spec.CompanyID, spec.AgentID)
	}
	if spec.Name == "" || spec.Name == "user" {
		return errors.New(`runner: agent name must be set and not "user"`)
	}
	if !slices.Contains([]string{ProviderGemini, ProviderOpenAI, ProviderAnthropic}, spec.Provider) {
		return fmt.Errorf("runner: unknown provider %q", spec.Provider)
	}
	if !slices.Contains([]string{TriggerHeartbeat, TriggerOnDemand}, spec.TriggerKind) {
		return fmt.Errorf("runner: unknown trigger kind %q", spec.TriggerKind)
	}
	if task != nil && task.ID <= 0 {
		return fmt.Errorf("runner: task needs an id, got %d", task.ID)
	}
	return nil
}

// taskMessage renders the wake's user message: the task to work, or a
// review prompt for a heartbeat with no assigned work.
func taskMessage(task *Task) *genai.Content {
	if task == nil {
		return &genai.Content{Role: "user", Parts: []*genai.Part{{
			Text: "Review your assigned work and act on it. Report what you did with a comment.",
		}}}
	}
	text := fmt.Sprintf("Work on task %d: %s", task.ID, task.Title)
	if task.Description != "" {
		text += "\n\n" + task.Description
	}
	return &genai.Content{Role: "user", Parts: []*genai.Part{{Text: text}}}
}

// userContent is the user message for this execution: an explicit resume
// message when the runtime supplies one (an approval decision or a
// continue prompt), otherwise the default wake message for the task.
func userContent(spec Spec, task *Task) *genai.Content {
	if spec.Message != "" {
		return &genai.Content{Role: "user", Parts: []*genai.Part{{Text: spec.Message}}}
	}
	return taskMessage(task)
}

// stepCall and stepResult are the tool activity extracted from an event.
type stepCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type stepResult struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response,omitempty"`
}

// runRecorder writes the run's step records: one row per event, in order,
// so a retry can see what was already recorded and skip it.
type runRecorder struct {
	db    *sql.DB
	runID int64
	seq   int
}

func (rc *runRecorder) record(ctx context.Context, ev *session.Event) error {
	kind, detail, err := describeEvent(ev)
	if err != nil {
		return fmt.Errorf("runner: describe step %d: %w", rc.seq, err)
	}
	if _, err := rc.db.ExecContext(ctx, `
		INSERT INTO run_steps (run_id, seq, kind, detail) VALUES (?, ?, ?, ?)`,
		rc.runID, rc.seq, kind, detail); err != nil {
		return fmt.Errorf("runner: record step %d: %w", rc.seq, err)
	}
	rc.seq++
	return nil
}

// resumeSeq points the recorder at the run's next step sequence: after a
// crash the recorded steps stay, so the retry records from MAX(seq)+1 and
// never re-records a step already checkpointed.
func (rc *runRecorder) resumeSeq(ctx context.Context) error {
	var maxSeq sql.NullInt64
	if err := rc.db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM run_steps WHERE run_id = ?`, rc.runID).Scan(&maxSeq); err != nil {
		return fmt.Errorf("runner: last step of run %d: %w", rc.runID, err)
	}
	if maxSeq.Valid {
		rc.seq = int(maxSeq.Int64) + 1
	}
	return nil
}

// describeEvent classifies an event and renders its detail: plain text for
// model and user turns, JSON for tool activity.
func describeEvent(ev *session.Event) (kind, detail string, err error) {
	var calls []stepCall
	var results []stepResult
	var text strings.Builder
	if ev.Content != nil {
		for _, part := range ev.Content.Parts {
			if part == nil {
				continue
			}
			switch {
			case part.FunctionCall != nil:
				calls = append(calls, stepCall{Name: part.FunctionCall.Name, Args: part.FunctionCall.Args})
			case part.FunctionResponse != nil:
				results = append(results, stepResult{
					Name: part.FunctionResponse.Name, Response: part.FunctionResponse.Response,
				})
			case part.Text != "" && !part.Thought:
				text.WriteString(part.Text)
			}
		}
	}
	switch {
	case len(calls) > 0:
		b, err := json.Marshal(calls)
		return "tool_call", string(b), err
	case len(results) > 0:
		b, err := json.Marshal(results)
		return "tool_result", string(b), err
	case text.Len() > 0:
		if ev.Author == "user" {
			return "input", text.String(), nil
		}
		return "model", text.String(), nil
	default:
		return "event", fmt.Sprintf("author: %s", ev.Author), nil
	}
}

// accumulate adds the usage metadata an event reports, exactly as the
// provider reported it. The first reported metadata clears Missing.
func (u *Usage) accumulate(ev *session.Event) {
	if ev.UsageMetadata == nil {
		return
	}
	md := ev.UsageMetadata
	u.PromptTokens += int(md.PromptTokenCount)
	u.CompletionTokens += int(md.CandidatesTokenCount)
	if md.TotalTokenCount > 0 {
		u.TotalTokens += int(md.TotalTokenCount)
	} else {
		u.TotalTokens += int(md.PromptTokenCount) + int(md.CandidatesTokenCount)
	}
	u.Missing = false
}

// lastText is the event's visible model text, for the run outcome.
func lastText(ev *session.Event) string {
	if ev.Content == nil {
		return ""
	}
	var text strings.Builder
	for _, part := range ev.Content.Parts {
		if part != nil && part.Text != "" && !part.Thought {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

func deref(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}
