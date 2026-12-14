# Proposal

## Why

When an operator creates a company and hires the first agent, the hire form
and the agent config-edit form ask for a provider and a model as bare free-text
fields. Nothing shows which providers the system supports, which of them this
server can actually run (an API key must be in the environment), or what model
names the provider offers — so the operator has to already know exact strings
like `gemini` + `gemini-2.5-pro`, and a typo'd provider is only rejected at run
time, after the agent is hired. This is the first thing a new operator hits in
the create-a-company → hire-first-agent flow, and it is a wall.

## What Changes

This change is in v0 scope. It touches the UI (templates and handlers) and the
ADK runner seam (a new model-catalog port); it adds no storage, no migration,
and no new audit events.

- The hire form and the agent config-edit form offer the provider as a choice
  of the three supported providers (`gemini`, `openai`, `anthropic`), each
  option marked with whether that provider's API key is configured on this
  server (resolved from `GOOGLE_API_KEY`/`GEMINI_API_KEY`,
  `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, mirroring how the runner resolves
  credentials).
- The model field is fetched live from the selected provider's API (through
  the provider SDKs, using the server's key) and presented as a choice of the
  models the provider actually offers. Fetching runs behind an explicit
  timeout with bounded retries and a short-lived in-memory cache; on failure or
  a missing key the field degrades to a text input with a readable note.
- The no-JavaScript baseline keeps working: the provider select and a model
  text input (with example model names as hints) render server-side, and every
  form action works without scripting. The live model list is an HTMX
  enhancement layered on the provider select.
- Hiring or editing config with a provider the system does not support is
  rejected at submit time with a readable error and the form re-renders with
  the submitted values. Today the runner only rejects it at run time, after
  the hire succeeded.
- Hiring with a provider whose API key is not configured is allowed, but the
  form marks it, so the operator knows runs will fail until the key is set.
  (Assumption: the key may be added before the agent's first run; blocking the
  hire would force a restart-and-refile dance.)
- A new `ModelCatalog` port in the runner package: provider metadata (name,
  key env var, configured flag) plus `Models(ctx, provider)`, implemented by
  an adapter over the provider SDKs. The provider SDKs (`google.golang.org/genai`,
  `github.com/openai/openai-go/v3`, `github.com/anthropics/anthropic-sdk-go`)
  are already in the dependency graph through ADK and become direct
  dependencies.

Out of scope (deferred, not smuggled in): fetching or managing API keys
through the UI (keys stay environment-resolved), a persisted model catalog,
and any change to company creation — provider and model remain per-agent
configuration.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `web-ui`: a new requirement covers the provider and model selection surface
  on the hire and config-edit forms: the supported-provider list with
  credential marks, the live model list with graceful degradation, the
  no-JavaScript baseline, and submit-time rejection of unsupported providers.
  The existing requirements (core views, works without JavaScript,
  first-run onboarding) are unchanged in intent; the new requirement refines
  how the hire step of onboarding presents configuration.

The `org-chart` domain spec is not modified: the domain keeps storing the
provider as an opaque string, and provider validity stays enforced at the
adapter boundaries (form submit and the runner's existing run-time check).

## Impact

- `internal/runner`: new `ModelCatalog` interface and SDK-backed adapter
  (provider metadata, configured check, model listing with timeout, bounded
  retries, TTL cache, credentials never logged or stored).
- `internal/web`: org chart templates (provider select, model field wrapper,
  HTMX wiring), a new GET fragment route for the model field, provider
  validation in the hire and config-edit handlers, a new catalog dependency
  on `web.New`.
- `cmd/nereus/main.go`: construct the catalog and pass it to `web.New`.
- `go.mod`: the three provider SDKs become direct dependencies (already
  indirect via ADK; no new third-party trees).
- No database schema change, no migration, no audit-event change (hire and
  config edits already record the full configuration payload).
- Specs: `openspec/specs/web-ui/spec.md` gains one requirement via the delta
  in this change.