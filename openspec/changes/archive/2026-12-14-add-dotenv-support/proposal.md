# Proposal

## Why

Today a run only works if the operator exports each provider API key into the
shell before starting the server (README: "a run needs that provider's API key
in the environment"). That is fragile for the primary local-first workflow:
keys are lost between shells, restarts, and service managers. Every other
single-binary Go server reads a `.env` file; nereus should too, natively.

## What Changes

- `nereus serve` loads a dotenv file into the process environment at startup:
  `.env` in the working directory by default, or an explicit path via a new
  `--env-file <path>` flag.
- Variables already present in the real environment win; the file only fills
  unset variables. No existing variable is ever overwritten.
- A missing default `.env` is fine (server starts as today). A missing or
  malformed explicitly-requested file, or any malformed line, is a readable
  error with a non-zero exit — values are never echoed into logs or errors.
- New small stdlib-only parser package `internal/dotenv` (no new dependency).
- Loaded keys flow through existing seams with no other changes: the ADK SDK
  credential resolution and the provider "Configured" state in the UI both
  read the process environment, so `.env`-provided keys simply work.
- README quickstart documents the `.env` file.

Assumptions (minor, recorded here): minimal dotenv syntax (no `$VAR`
expansion), load happens once at startup (editing `.env` requires a restart),
and execution stays in-process — the executor seam is untouched.

## Capabilities

### New Capabilities

- `serve-config`: how the serve process is configured at startup — the env
  file it loads, precedence against the real environment, and how load
  failures surface to the operator.

### Modified Capabilities

None. Execution (agent-runtime), storage, and the web UI requirements are
unchanged; the UI's provider "Configured" state already resolves from the
process environment at call time and picks up loaded keys for free.

## Impact

- Code: `cmd/nereus/main.go` (load step in `runServe`), `internal/config`
  (`--env-file` flag), new `internal/dotenv` package with tests.
- Dependencies: none added (stdlib parser by project rule).
- Docs: README quickstart mentions `.env`; `.gitignore` already excludes
  `.env`.
- In v0 scope: yes — pure operator convenience for the single-operator
  localhost deployment. Touches no deferred feature. Stack components
  touched: CLI/config only; ADK runner, executor, storage, and UI are
  consumers of the process environment, unchanged.