# Tasks

## 1. Prerequisite and fragment lock

- [x] 1.1 Prerequisite: `provider-model-picker` is synced and archived so `openspec/specs/web-ui/spec.md` contains `### Requirement: Live model list` (the REMOVED target); verified with `grep -c "### Requirement: Live model list" openspec/specs/web-ui/spec.md` returning 1
- [x] 1.2 Add the locked-state branch to `internal/web/templates/model_field.html` (disabled input with the existing note when there are no models and no current model; enabled input holding the current model when one exists; select unchanged when models exist) and cover it with `internal/web` tests using a fake catalog: hire fragment locked without a key, edit fragment keeps the current model, select with models; verify with `go test -coverprofile=/tmp/web.cov ./internal/web` — new branches covered and the package at >=90% line/branch coverage (report the baseline if the package sits below it)

## 2. End-to-end verification

- [x] 2.1 Verify in a real browser: the hire form without a configured key shows a disabled model field with the readable note and a model-less submission is rejected readably with no agent created; with a configured key the field is a dropdown of that provider's models; the config-edit form keeps the current model editable and saves
- [x] 2.2 Run the repo gate: `go build ./...`, `golangci-lint run`, and `go test ./...` with `-coverprofile`, reporting per-package line/branch coverage (>=90% for touched packages)

## Workflow follow-up

- Run the red-team security review (read-only security-reviewer agent) over each phase's code per the apply guidance before the next phase.
- Archive this change once review requirements are satisfied; confirm the merged web-ui spec still states the v0 perimeter and the two seams.