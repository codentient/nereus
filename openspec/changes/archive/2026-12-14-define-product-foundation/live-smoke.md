# Live smoke run — task 3.2 (ADK runner)

One real agent wake against a live provider, recorded to prove the runner
drives a model end to end: it hands the conversation to the provider, executes
built-in tools, records every step, and persists usage as the run's cost.

## Run

| field | value |
| --- | --- |
| date | 2026-12-13 |
| provider | Gemini |
| model | `gemini-3.5-flash-lite` |
| agent | Aria (research analyst), instructions "Be concise." |
| task | "Smoke test" — post a single comment saying the smoke test passed, then stop |
| trigger | on-demand |

## Recorded run

| field | value |
| --- | --- |
| session | `10995838-2eef-491f-b262-8195ac70753e` |
| run status | `done` |
| outcome | "I have successfully posted the comment for the smoke test as requested." |
| steps | 3 — `tool_call`, `tool_result`, `model` |
| cost (tokens) | prompt 1281, completion 42, total 1323, `usage_missing = false` |
| tool effect | 1 comment posted on the task via `post_comment` |

The agent was woken with the task message, called `post_comment`, received the
tool result, and produced a final text answer. Usage was recorded exactly as the
provider reported it; `cost_cents` stays 0 because prices are never guessed —
the caps are denominated in the recorded token counts.

## Findings from the run

- **Model retirement.** `gemini-2.5-flash` is no longer available to new users
  (`404 NOT_FOUND`); the API directs to `gemini-3.5-flash-lite`, which this run
  used. Model names are per-agent config, not baked into the runner.
- **In-memory session bug, found and fixed.** The first live attempt failed with
  `GenerateContentRequest.contents: contents is not specified`. The ADK runner
  reads `Events()`/`State()` from the session object it was handed and never
  reloads it, so `AppendEvent` had to mirror each event back into that object —
  writing to SQLite alone left the model with an empty conversation. The fake
  model and the conformance suite both missed it (the fake ignores the request;
  the suite reloads via `Get`). Fixed in `internal/runner/session.go`
  (`sqlSession.applyEvent`) and covered by
  `TestSessionServiceAppendUpdatesInMemorySession` and
  `TestRunHandsTheConversationToTheModel`.

## Reproduce

Seed a company, agent, and task; open a store; then:

```go
a := runner.NewADK(db)
res, err := a.Run(ctx, runner.Spec{
    CompanyID: companyID, AgentID: agentID, Name: "Aria",
    Instructions: "Be concise.", Provider: runner.ProviderGemini,
    Model: "gemini-3.5-flash-lite", TriggerKind: runner.TriggerOnDemand,
}, task)
```

with `GOOGLE_API_KEY` set in the environment. The key is read by the genai
client and is never written to disk.