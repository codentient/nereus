# Design

## Context

See proposal.md — Why. The picker (`provider-model-picker`, implemented)
renders the model field through `modelField` in `internal/web/web.go`: the
`runner.ModelCatalog` answers with models (a `<select>`), or one of four
unavailable outcomes the handler maps to a static note over a free-text
input — `ErrKeyMissing`, `ErrKeyRejected`, any other fetch error, or an empty
list. The fragment is always a 200 because htmx does not swap error statuses.
The catalog gates on `providerConfigured` before any SDK call, fetches with
two 5 s attempts in-process, and caches outcomes briefly. Verified on this
machine: with a configured key the fragment returns a real `<select>`; the
degraded text input appears only on the unavailable paths. This change
replaces the free-text degrade with a lock on the scripted path.

## Goals / Non-Goals

**Goals:**

- Lock the hire form's model field when the list is unavailable, with the
  existing readable note as the reason.
- Keep the config-edit form usable when the list is unavailable.
- Keep the no-scripting contract and the always-200 fragment contract.
- Zero changes to the catalog, runner, executor, and storage.

**Non-Goals:**

- No hot reload or watch of the model list (restart remains the refresh
  path, per the existing requirement).
- No server-side lock check for direct POSTs: the existing model-required
  validation stays the backstop.
- No change to the no-scripting server-rendered field.
- No change to the provider select; note wording changes only where it
  instructed manual entry, which the lock removes.

## Decisions

1. **Template branch, not handler logic.** The handler already passes
   `Models` and `Current` to the fragment. The lock is a rendering rule:
   `{{if .Models}}` select (unchanged); `{{else if .Current}}` enabled input
   holding the current model; `{{else}}` disabled input. The catalog stays
   untouched; the handler keeps its four unavailable branches and their
   readable notes, reworded only where a note instructed manual entry —
   which the lock removes — and the diff stays minimal. Alternative
   considered: a `Locked` flag computed in the handler — rejected as
   duplicated state for one branch.

2. **Disabled `<input>`, not a disabled `<select>`.** An empty disabled
   select renders a blank dropdown with no affordance and no room for the
   note; a disabled text input plus the existing note states both the lock
   and the reason. Alternative considered: disabled select with a placeholder
   option — rejected as visual noise.

3. **Current-model exception on the edit form.** The config-edit form always
   has a current model; disabling there would block unrelated edits (role,
   capabilities) whenever a provider is unreachable. The current model was
   validated when the agent was hired, so keeping it editable is safe. The
   hire form has no current model, so the lock applies there.

4. **Submit rejection is the existing validation.** A disabled input is not
   submitted, so the hire handler's model-required validation rejects the
   submission with a readable error and creates no agent — the scenario's
   outcome without new server code. The lock is a UX affordance, not a
   security boundary: this is a single-operator localhost deployment, and a
   direct POST carrying a model name still passes validation. Documented and
   accepted.

5. **No-scripting path unchanged.** Without scripting the fragment is never
   fetched, so the initial server-rendered field stays an enabled text input
   and the form remains fully usable — the existing "form works without
   scripting" requirement stays true. The inconsistency between the scripted
   lock and the no-scripting fallback is intentional and stated in the
   requirement.

6. **Seams untouched.** The list fetch stays in-process behind the existing
   catalog (the runner seam's neighbor); execution stays behind the executor
   seam; nothing is persisted; a restart re-fetches. No ADK, executor,
   storage, or Temporal code is touched.

## Risks / Trade-offs

- An operator may read the disabled field as a bug → the notes name the fix
  or the lock ("set it and restart", "model selection stays locked").
- Scripted lock vs no-scripting text input looks inconsistent → stated in
  the requirement; the no-scripting contract was an explicit earlier
  decision.
- Direct POST bypasses the lock → accepted: not a security boundary; the
  validation backstop and the localhost perimeter cover it.
- The edit-form exception may confuse → the requirement names the reason
  (unrelated edits must not be blocked).

## Migration Plan

Additive UI behavior change in pre-alpha; rollback is reverting the template
branch. No data, config, or API migration.

## Open Questions

None.