# Design

## Context

See proposal.md — Why. Today `runServe` (cmd/nereus/main.go) parses `--addr`
and `--data-dir` via `internal/config.Parse`, then opens SQLite, starts the
jobs engine, builds the ADK runner and web app. Provider credentials are
resolved from the process environment in two places: the ADK SDK at model
construction (internal/runner/adk.go) and the UI's Configured state
(`providerEnvKeys` in internal/runner/providers.go, read at call time).
Nothing writes to the process environment today. `.env` is already in
.gitignore. Project rules: stdlib-first, no unjustified dependencies, no
secrets in logs or errors, readable failure with non-zero exit, >90%
coverage per package.

## Goals / Non-Goals

**Goals:**

- A small, fully tested dotenv loader in `internal/dotenv`, stdlib only.
- Wire it into `serve` startup so exported-or-file keys behave identically
  downstream (runner, UI, SDK).
- Fail loudly and safely on bad input; never leak values.

**Non-Goals:**

- No `$VAR`/`${VAR}` interpolation, no multi-line values, no `.env.local` /
  `.env.<stage>` cascades, no watch-and-reload, no per-agent env scoping, no
  config file format (TOML/YAML) — the file is credentials-shaped, not
  app-config-shaped.
- No changes to the ADK runner seam, executor seam, storage, or UI code.

## Decisions

1. **Hand-rolled parser in `internal/dotenv`, not `github.com/joho/godotenv`.**
   The supported grammar is ~100 lines and fully table-testable; the project
   rule is stdlib-first with no unjustified dependencies, and godotenv's
   extras (interpolation, Overload, file globbing) are exactly the parts we
   do not want. Alternative considered: godotenv — rejected on the dependency
   rule and because its semantics (env expansion) would widen the security
   surface for no v0 need.

2. **Grammar (documented in README, pinned by tests).** Line-based:
   - Blank lines and lines whose first non-space char is `#` are skipped;
     a trailing `#` comment is stripped from unquoted values only.
   - Optional leading `export ` prefix, then `KEY=VALUE`; split on the first
     `=`. KEY must match `[A-Za-z_][A-Za-z0-9_]*`.
   - Values: bare (trimmed), single-quoted (literal, no escapes), or
     double-quoted with `\n`, `\t`, `\"`, `\\` escapes. `KEY=` sets the empty
     string, which the provider checks already treat as unconfigured.
   - `\r\n` line endings and a leading UTF-8 BOM are tolerated. No
     interpolation: `$` is an ordinary character.
   - Any other line is malformed: error naming file and line number, value
     never included in the message.

3. **Precedence: real environment wins; loader never overwrites.** Matches
   godotenv `Load` semantics and the spec: an operator's exported key always
   beats a stale file. Alternative: overwrite — rejected, it would silently
   change behavior of existing deployments and make debugging harder.

4. **File resolution: CWD `.env` default, `--env-file` override.** The flag
   lives in `internal/config` (new `EnvFile` field, default `""`); missing
   default file is a no-op, missing explicit file is an error (spec).
   Alternative: `<data-dir>/.env` — rejected: the data dir owns the SQLite
   file, and CWD is the ecosystem convention operators expect.

5. **Load point: `runServe`, after `config.Parse`, before `store.Open`.**
   Loading before anything reads the environment guarantees the SDK, the
   provider catalog, and any future env consumer see the values; `config.Parse`
   itself stays pure (no side effects) so its tests remain hermetic. The
   loader takes an `io.Reader`-shaped seam internally (`Parse(r io.Reader)`)
   with `os.Open`/`os.Setenv` only at the edges, keeping it testable without
   touching the real process environment.

6. **Hygiene:** one `slog.Info("env file loaded", "path", …, "vars", n)` per
   successful load — count and path, never names or values; error messages
   carry file+line only. Duplicates within one file: last assignment wins
   (matches dotenv convention), then precedence rule 3 applies.

## Risks / Trade-offs

- Grammar drift from other dotenv implementations → README documents the
  exact supported subset; unsupported syntax fails loudly at the offending
  line instead of being silently misparsed.
- A committed `.env` leaks keys → already gitignored; errors and logs never
  echo values; godoc on the package states the contract.
- Process-environment mutation is global and one-shot → acceptable for the
  single-operator v0; documented as "edits need a restart" in spec and README.
- Empty-string values (`KEY=`) could shadow an exported key → they cannot:
  precedence rule 3 means exported keys are never touched.

## Migration Plan

Additive, pre-alpha: no data, API, or config-file migration. Rollback is
deleting the `.env` file or dropping the flag; behavior reverts to
export-only.

## Open Questions

None.