# Tasks

## 1. dotenv parser package

- [x] 1.1 Implement `internal/dotenv` parser per design decision 2 (grammar: comments, `export` prefix, single/double quotes with `\n` `\t` `\"` `\\` escapes, bare-value trailing comments, CRLF, BOM, no interpolation; malformed line errors name file+line only) with table-driven tests covering every grammar branch and malformed cases; verify with `go test -coverprofile=/tmp/dotenv.cov ./internal/dotenv` at >=90% line and branch coverage
- [x] 1.2 Implement the load seam (`Parse(io.Reader)` plus a file loader that opens the path and applies variables without overwriting existing environment variables, returning the applied count); tests cover precedence via `t.Setenv`, missing-file-vs-explicit-path errors, empty values, and in-file duplicates (last wins); verify with the same `-coverprofile` run at >=90% line and branch coverage

## 2. serve integration

- [x] 2.1 Add the `--env-file <path>` flag to `internal/config` (`EnvFile` field, default empty, documented in flag usage) with tests for parsing and help output; verify with `go test -coverprofile=/tmp/config.cov ./internal/config` at >=90% line and branch coverage
- [x] 2.2 Wire the load into `runServe` after `config.Parse` and before `store.Open`: default CWD `.env` (missing file is a no-op), explicit `--env-file` must exist, one `slog.Info` with path and applied count (never values); errors propagate to a non-zero exit; tests in `cmd/nereus/main_test.go` cover loaded-keys-precedence, missing explicit file, and malformed file; verify with `go test -coverprofile=/tmp/main.cov ./cmd/nereus` at >=90% line and branch coverage

## 3. Docs and end-to-end verification

- [x] 3.1 Document `.env` support in the README quickstart: default `.env` location, `--env-file` flag, the supported syntax subset, environment precedence, and restart-to-apply semantics; verify by running the documented commands against a sample `.env` and observing the described behavior
- [x] 3.2 Verify the spec's UI scenario in a real browser: start `nereus serve` in a directory with `.env` providing `GOOGLE_API_KEY` (nothing exported) and confirm the UI shows Gemini as configured, and that an exported shell key still wins over the file value
- [x] 3.3 Run the repo gate: `go build ./...`, `golangci-lint run`, and `go test ./...` with `-coverprofile`, reporting per-package line/branch coverage (>=90% for touched packages)

## Workflow follow-up

- Run the red-team security review (read-only security-reviewer agent) over each phase's code per the apply guidance before the next phase.
- Archive the change once review requirements are satisfied; confirm the merged spec still states the v0 perimeter and the two seams.