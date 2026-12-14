// Package runner is the seam between the runtime and agent execution: the
// only interface the runtime knows (design D3), implemented in v0 by an
// in-process ADK executor. An external backend (Temporal via Helm chart)
// becomes a later implementation of the same interface.
//
// A Run executes one agent wake against one task: it builds the agent from
// the stored configuration, drives it through ADK with the built-in tools
// (post comment, create subtask, request approval, record ledger entry),
// persists the conversation session so a retry resumes with context, and
// records the run, its steps, and the usage metadata the provider reported.
//
// Usage is recorded exactly as reported — token counts, never guessed
// prices; a provider that reports nothing records zero and is flagged.
package runner

import (
	"context"
)

// Provider names a model backend an agent can be configured with.
const (
	ProviderGemini    = "gemini"
	ProviderOpenAI    = "openai"
	ProviderAnthropic = "anthropic"
)

// Spec is the runtime's instruction to run one agent wake: which agent,
// with which stored configuration, waking on which trigger.
type Spec struct {
	CompanyID int64
	AgentID   int64
	// Name is the agent's name; it names the ADK agent and may not be
	// empty or "user" (ADK reserves that name).
	Name string
	// Instructions is the agent's stored instruction set.
	Instructions string
	// Provider selects the model backend: gemini, openai, or anthropic.
	Provider string
	// Model is the provider's model name, e.g. "claude-sonnet-4-5".
	Model string
	// SessionID resumes a previous conversation session; empty starts a
	// new one. The runner returns the session it used in Result.
	SessionID string
	// RunID resumes an existing run instead of starting a new one: a
	// crash retry or an approval continuation keeps the same run record
	// and records steps from its next checkpoint, with the session
	// context intact. Zero starts a new run.
	RunID int64
	// TriggerKind says what woke the agent: heartbeat or on_demand.
	TriggerKind string
	// Message is the user message for this execution. Empty uses the
	// default wake message for the task; a resume sets it to carry the
	// approval decision or a continue prompt into the session.
	Message string
}

// Task is the work item the agent wakes on. A heartbeat review with no
// assigned work may pass a nil Task.
type Task struct {
	ID          int64
	Title       string
	Description string
}

// Usage is the token usage a provider reported for a run, recorded exactly
// as reported. Missing is true when the provider reported no usage
// metadata at all; the counts are then zero.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	Missing          bool
}

// Result is what a run leaves behind for the runtime: the run record it
// wrote or resumed, the session to resume next time, a readable outcome,
// the recorded usage, and how many steps the run took.
type Result struct {
	// RunID is the run record this execution wrote or resumed.
	RunID     int64
	SessionID string
	Outcome   string
	Usage     Usage
	Steps     int
}

// Runner executes agent wakes. Implementations own the agent build, the
// session persistence, the run and step records, and the usage recording.
type Runner interface {
	Run(ctx context.Context, spec Spec, task *Task) (Result, error)
}
