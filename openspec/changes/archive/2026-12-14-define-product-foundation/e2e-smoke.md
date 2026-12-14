# End-to-end happy path — task 4.2

One scripted browser run driving the whole product loop against a live
provider: company, org chart, task, assignment, wake, agent run, approval
request, approval, resume, done — with the audit trail recording every step.

## Run

| field | value |
| --- | --- |
| date | 2026-12-14 |
| provider | Gemini |
| model | `gemini-3.5-flash-lite` |
| company | Acme Agents — "Run a model AI agent company end to end." |
| agents | Ada (CEO, top of tree); Aria (research analyst, reports to Ada) |
| task | "Summarize this week's AI news for the team" — one paragraph, five bullets at most, posted as a comment |
| trigger | on_demand — the "Wake now" button on Aria's org node |

## Flow (all through the browser UI)

1. Serve from an empty data directory; the home page shows the guided empty
   state ("No companies yet").
2. Create the company from the guided form.
3. Hire Ada (CEO, top of tree), then Aria (analyst, reporting to Ada) on the
   org page.
4. Create the task on the task board — it hangs under the company goal.
5. Assign the task to Aria from the task page.
6. Click "Wake now" on Aria's org node — the wake job queues.
7. A worker claims the wake; Aria runs on Gemini and calls `request_approval`;
   the run parks in `waiting_approval` (it holds no compute while it waits).
8. The approval appears on the governance page; approve it with a comment.
9. The resume job continues Aria's session; she calls `post_comment`; the run
   finalizes.
10. Set the task status to done on the task page.
11. The audit page shows the complete trail.

## Recorded run

| field | value |
| --- | --- |
| run | 1 — `done`, trigger `on_demand`, 09:54:36 → 09:55:00 UTC |
| session | `f8ca120f-61cb-4750-97a0-8fdd032c3c93` |
| steps | 6 — `tool_call` (request_approval), `tool_result` (pending), `event`, `tool_call` (post_comment), `tool_result` (posted), `event` |
| outcome | "completed" — the model produced no closing text in either phase; the runner falls back to "completed" when there is no final message |
| usage | 1990 total tokens, `usage_missing = false`; `cost_cents` stays 0 — prices are never guessed |
| approval | "May I complete the task to summarize this week's AI news and post it as a comment?" — approved with "Approved — proceed and post the summary." |
| comment | Aria posted the summary (one paragraph plus four bullets), comment_id 1 |

## Audit trail (10 events)

company.created → agent.hired (Ada) → agent.hired (Aria) → task.created →
task.assigned (→ Aria) → task.assigned (re-assignment, no-op) →
approval.requested (agent) → approval.decided (operator) →
task.comment_added (agent) → task.status_changed (todo → done)

## Findings

- **Wake had no production surface.** `runtime.Submit` had no caller outside
  tests; the e2e path exposed it. Added
  `POST /companies/{id}/org/agents/{agent}/wake` and a "Wake now" button on
  each org node, with the same-origin guard and tests (queue, reject, store
  failure). The handler marks the trigger `on_demand` — an empty trigger kind
  would be recorded as a heartbeat.
- **The assign form did not show the current assignee.** The select always
  read "— unassigned —" after an assignment. Fixed: exactly one option is
  selected (agent, operator, or unassigned), covered by
  `TestTaskPagePreselectsAssignee`.
- **Approval parking works under a real run.** The run held in
  `waiting_approval` from 09:54:37 to 09:54:58 UTC with zero compute; the
  resume continued the same session and the agent posted its comment
  afterwards.

## Reproduce

```sh
go build -o nereus ./cmd/nereus
set -a; . ./.env; set +a   # GOOGLE_API_KEY for Gemini
./nereus serve --addr 127.0.0.1:7333 --data-dir /tmp/nereus42-data
```

Then walk the flow above in a browser. The recorded run's data directory is
`/tmp/nereus42-data`.