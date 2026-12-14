# Design

## Context

See proposal.md — Why. The current state that shapes the approach:

- The hire form and the config-edit form (`internal/web/templates/org.html`)
  take provider and model as free-text inputs. `orgchart.validateConfig`
  only requires them non-empty; the runner rejects unknown providers at run
  time (`validateSpec`), after the hire already succeeded.
- Provider knowledge lives in `internal/runner`: the constants
  `ProviderGemini`/`ProviderOpenAI`/`ProviderAnthropic` and `providerModel`,
  which builds each ADK model with an empty client config so the SDK
  resolves credentials from the environment (`GOOGLE_API_KEY`/
  `GEMINI_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`).
- All three provider SDKs are already in the dependency graph through ADK
  and each exposes a model-list API: `genai` `Models.List`, `openai-go`
  `Models.List`, `anthropic-sdk-go` `Models.List`.
- The UI is server-rendered HTML with vendored htmx (loaded in
  `layout.html`); htmx is used today only for the SSE live feed. No
  user-written JavaScript ships, and every core action must work with
  scripting disabled.
- `web.New` takes the concrete services; `internal/web` already imports
  `internal/runner`. Org mutations funnel errors through
  `afterOrgMutation`, which renders an `orgchart.ValidationError` back on
  the org page's hire-form error area.

## Goals / Non-Goals

**Goals:**

- Provider and model choices on the hire and config-edit forms that answer
  "what can I use here?" — supported providers with credential status, and
  the models each provider actually lists.
- Form-time provider validation aligned with the runner's run-time check.
- A model-catalog capability behind the ADK runner seam, so provider
  integration details stay in one package and the domain stays pure.

**Non-Goals:**

- No change to company creation: provider/model stay per-agent.
- No API-key management through the UI; keys stay environment-resolved.
- No persisted model catalog, no database change, no new audit events.
- No change to execution: the `Runner` interface, the in-process executor,
  and the SSE live feed are untouched.

## Decisions

### D1: The catalog is a port in the `runner` package

`internal/runner` gains a small interface and provider metadata:

```go
// ProviderInfo describes one supported provider for the UI.
type ProviderInfo struct {
    Name       string // "gemini", "openai", "anthropic"
    Configured bool   // an accepted API-key env var is set
}

// KnownProviders lists the supported providers in display order, with the
// credential state of this process resolved at call time.
func KnownProviders() []ProviderInfo

// ModelCatalog lists the models a provider offers. The web layer consumes
// the interface; the SDK-backed adapter lives in this package.
type ModelCatalog interface {
    Models(ctx context.Context, provider string) ([]string, error)
}
```

Why here: the runner package already owns provider identity (the constants)
and provider integration (the ADK model construction), and `internal/web`
already imports it. This keeps the catalog behind the ADK runner seam, per
the project's architecture rule — the domain (`orgchart`) never learns which
providers exist, and the web layer never touches a provider SDK.

Alternatives considered: a new `internal/providers` package (splits provider
knowledge across two packages for no boundary gain); extending the `Runner`
interface (it is the execution seam the runtime consumes — listing models is
a different concern and would widen every `Runner` fake); putting it on
`runtime.Service` (runtime schedules wakes; it does not know providers).

### D2: The adapter calls the provider SDKs directly

`Models` builds the provider's client the same way `providerModel` does —
empty config, environment-resolved credentials — and calls the SDK's list
API (`genai` `Models.List`, `openai-go` `Models.List`,
`anthropic-sdk-go` `Models.List`), mapping each SDK's model shape to a name.
The three SDKs become direct dependencies; they are already in the graph
through ADK, so no new third-party trees arrive.

Paginated responses are drained with a cap (a few pages, a few hundred
models) so a pathological response cannot bind the request. The full list is
shown unfiltered: filtering out embedding/TTS-style models would be
provider-specific guesswork, and a model the operator cannot use yet does
harm only as noise.

Alternatives considered: raw HTTP against provider endpoints (reimplements
auth, headers, and pagination the SDKs already handle); going through ADK's
model packages (they expose `NewModel` only — no listing).

### D3: In-memory TTL cache with single-flight, nothing persisted

Successful lists are cached per provider for a short TTL (five minutes);
concurrent misses for the same provider share one fetch (single-flight), so
a page with many config-edit forms cannot stampede the provider API. Nothing
is written to SQLite: the list is transient provider state, and persisting
it would add a migration and a staleness problem for no operator value.
After a restart the cache is empty and the first request re-fetches — the
spec states this explicitly.

The cache doubles as the rate limit for the fragment endpoint (D4): at most
one provider API call per provider per TTL window, however many requests
arrive.

Alternatives considered: no cache (a provider API round trip on every
provider change, and stampedes across the org page's forms); persisting to
SQLite (staleness management, migration, restart semantics — all for data
that is minutes old at best).

### D4: The model field is an HTMX fragment endpoint

A new read-only route serves the model field as an htmx fragment:

```
GET /companies/{id}/org/model-field?provider=<name>[&current=<model>]
```

The handler calls the catalog and renders the model-field markup: a
`<select>` of the provider's models when the list is available, otherwise a
text input with example model names and a readable note (fetch failed, key
missing, key rejected, or unknown provider). It always answers 200 with a
usable field — htmx does not swap error statuses, and a degraded field beats
a dead one. The route is scoped like the other org routes; being a GET with
no body it needs no origin guard (the guard exists for mutations) and no
body cap.

Form wiring:

- **Hire form**: the provider `<select>` carries `hx-get` to the endpoint,
  `hx-target` on a wrapper around the model field, `hx-trigger="change"`.
  htmx appends the select's value as the `provider` query parameter. The
  baseline (no JS, or before any change) is a text input with example
  hints — the form is complete and submittable without scripting, per the
  web-ui spec.
- **Config-edit form**: same wiring, plus `hx-trigger="load"` so the form
  shows the current agent's provider's models when the org page renders
  (the agent's provider is known; this is the direct answer to "I cannot
  see a list of models"). `current` carries the agent's stored model so the
  select can keep it selected when the provider's list omits it (a model
  hired earlier that the provider no longer lists must not silently vanish
  from the field). Single-flight plus the cache make the per-form load
  fetches cheap.
- Wrapper ids are unique per form (`hire-model`, `model-field-<agentID>`)
  so SSE swaps and multiple config forms cannot cross targets.

Alternatives considered: JSON endpoint plus JavaScript (the project ships
no user-written JS); server-rendering every configured provider's models
into the page at render time (a cold page render would block on up to three
provider API calls, and the hire form has no selected provider to render
for).

### D5: A `<select>` when the list loads, a text input otherwise

The fetched list renders as a visible `<select>` — the operator's complaint
is not seeing a list, and a select shows it outright. A datalist was
rejected: it hides the list behind typing or browser-specific focus
behavior. The text input fallback covers every degraded path (fetch failed,
missing key, unknown provider), so no operator is ever stuck without a way
to submit. Trade-off: while a select is showing, a model the provider
lists nowhere (brand-new release inside the TTL window) cannot be typed —
accepted, because the list is fetched live and the window is five minutes;
the `current` parameter protects the config-edit case.

### D6: Provider validation lives in the web handlers

`hireAgent` and `editAgentConfig` check the submitted provider against
`runner.KnownProviders()` before calling the org service, and answer with
an `orgchart.ValidationError` carrying a readable message. The existing
`afterOrgMutation` path then renders it on the org page with the form
values intact — no new error plumbing.

Why not the domain: `orgchart` is pure and must not import the runner seam;
which providers exist is an integration fact, not an agent invariant. The
domain keeps storing the provider as an opaque string, and the runner's
run-time `validateSpec` check stays as defense in depth for agents hired
before this change.

### D7: Unconfigured providers stay selectable, with a visible warning

The provider select lists all three providers; each option is labeled with
its credential state, and a server-rendered note under the field names the
providers lacking a key ("runs using them will fail until the key is set").
Hiring with one is allowed: the key may be added before the first run, and
blocking the hire would force the operator to restart the server, re-file
the form, and guess. The note is static text precisely so it works without
scripting, when no selection event exists to react to.

### D8: Fetch discipline

Each catalog fetch runs with an explicit five-second context timeout and
one bounded retry with a short backoff, retried only for transient
failures (network errors, 5xx, 429); an auth rejection (401/403) is not
retried — the note says the key was rejected. Failures log one slog line
with the provider and the reason; SDK error strings never carry the key
(the genai client sends it as a header), and no fetched list or credential
is ever written to storage. This is the project's external-systems rule
applied to a new boundary crossing.

## Risks / Trade-offs

- [A model released inside the TTL window is missing from the select] →
  Five-minute window; the config-edit `current` parameter keeps the stored
  model selectable; the text-input fallback on any fetch failure means the
  field is never the only path. Accepted.
- [Provider API outage or slow response degrades the form] → Every degraded
  path renders a working text input with a readable note; page rendering
  never blocks on a provider call (the hire form fetches only on change,
  the config-edit load fetches are single-flighted and cached).
- [Many config-edit forms fire load fetches on one org page] → Single-flight
  per provider plus the TTL cache bounds it to one cold fetch per provider.
- [The fragment endpoint has no origin guard] → It is a GET with no side
  effects beyond a cached provider read; v0 has no authentication and runs
  on localhost, consistent with the existing guard's documented scope. The
  cache caps how often it can trigger provider API calls.
- [`web.New` grows a parameter] → One interface parameter; `main.go` and the
  web tests construct the catalog (a fake for tests, the SDK adapter in
  production). Mechanical.
- [Example model names in hints go stale] → They are hints, not constraints;
  the live list is the source of truth when it loads.

## Migration Plan

No schema change and no migration: deploy is a rebuild and restart. Rollback
is the previous binary — nothing persisted references the catalog. Agents
hired before this change keep their stored provider strings; the run-time
validation is unchanged for them.

## Open Questions

- The exact example model names shown in the text-input hints: pick current
  names per provider at implementation time (they are hints only).