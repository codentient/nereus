# Changelog

## v0.1.0 — 2026-12-17

First release. The v0 perimeter from the product-foundation change: a
self-hosted control plane for AI agent companies — org chart, task
hierarchy, budget ledger, approval gates, and an append-only audit
trail — with agents on Google ADK behind an HTML-over-HTMX UI, one
SQLite file for state, and checkpointed execution.

Included beyond the foundation: dotenv support at startup
(`--env-file`), the provider/model picker on the org page, and the
static landing page under `site/`, deployed to GitHub Pages.

### Release gate: end-to-end run

2026-12-17, fresh data directory, live provider Gemini, model
`gemini-3.5-flash-lite`, driven through the browser UI: company
created, two agents hired (Ada, CEO; Aria, research analyst reporting
to her), two tasks assigned to Aria, both woken on demand. Run 1
summarized and commented on task 1 without asking; run 3 (task 2)
called `request_approval`, parked in `waiting_approval` from 20:03:45
to 20:04:01 holding no compute, resumed in the same session after the
operator approved with a comment, and posted the digest. Aria also
created a subtask through the `create_subtask` tool. Three runs, all
`done`, `usage_missing = false` on each (1533 / 1532 / 3363 total
tokens; `cost_cents` stays 0 — prices are never guessed), and the
audit page shows the complete 17-event trail from `company.created`
to the final `task.status_changed`.

Findings from the run, fixed in this release:

- The task page's status select did not preselect the task's current
  status, so submitting it untouched silently reverted the status.
  Fixed; pinned by `TestTaskPagePreselectsStatus`.
- A task created through an agent's tool call was audited as an
  operator action. `tasks.Service.Create` now takes the actor, like
  `AddComment` already did; pinned by `TestCreateRecordsAgentActor`.

Observations, not bugs: a wake runs every assigned task that is not
done (task 1 ran twice because the operator had not marked it done),
and creating a task with an assignee records the assignee in the
`task.created` payload rather than as a separate `task.assigned`
event.
