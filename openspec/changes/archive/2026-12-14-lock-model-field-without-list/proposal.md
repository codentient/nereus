# Proposal

## Why

When a provider's model list cannot be fetched — missing or rejected key,
fetch failure, or an empty list — the model field degrades to a free-text
input, so the operator can submit a made-up model name that only fails at
run time. The operator asked for the field to be locked instead: no list, no
typed model. (The picker itself is not broken: with the current build and a
configured key the field renders a real dropdown — the text field an operator
saw came from a server process started before `.env` support existed, and a
restart fixes that without code changes.)

## What Changes

- The HTMX model-field fragment renders the hire form's model field
  **disabled**, with the existing readable note, whenever the list is
  unavailable and the form has no current model; submitting without a model
  fails with a readable error and creates no agent (the existing
  model-required validation is the backstop).
- The agent config-edit form keeps the agent's current model **editable**, so
  an unavailable list cannot block unrelated edits.
- The no-scripting path is unchanged: a server-rendered text input keeps the
  form fully usable without scripting.
- The catalog, runner, executor, and storage are untouched; the fetch stays
  in-process and is re-fetched after a restart.
- `web-ui` requirement "Live model list" is removed and replaced by two
  requirements: "Model list fetch" (live in-process fetch, restart semantics,
  no-scripting contract) and "Model field locked without a list" (disabled
  field, edit-form exception, readable submit rejection). The tool refuses to
  drop a scenario under MODIFIED, so the replacement is remove-then-add.

Prerequisite (done): `provider-model-picker` was synced and archived first —
its delta put "Live model list" into the main `web-ui` spec, the requirement
this change removes.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `web-ui`: "Live model list" is removed; "Model list fetch" keeps the
  fetch/restart/no-scripting contract, and "Model field locked without a
  list" owns the disabled-field behavior, the config-edit exception, and the
  readable submit rejection.

## Impact

- Code: `internal/web` — the `modelField` handler and
  `templates/model_field.html` fragment; tests in `internal/web`.
- Stack components touched: UI (server-rendered fragment over HTMX) only. No
  ADK runner, executor, storage, or Temporal involvement; no new dependency.
- Docs: none required — the fragment note already carries the readable
  reason; README does not document the model field.
- In v0 scope: yes — operator-facing form behavior on the single-operator
  localhost deployment. Touches no deferred feature.