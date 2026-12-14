# Spec Delta: serve-config

## Purpose

How the serve process gets its runtime configuration at startup: the dotenv
file it loads, how loaded variables rank against the real environment, and
how load failures surface to the operator.

## ADDED Requirements

### Requirement: Startup env file load
At startup the serve command SHALL load environment variables from a dotenv
file into the process environment: `.env` in the working directory by
default, or the path given by `--env-file`. Variables already set in the real
environment MUST NOT be overwritten; the file only fills unset variables. A
missing default `.env` is not an error. The file is read once, at startup;
agent execution stays in-process behind the executor seam and is unaffected
by this load.

#### Scenario: Keys load from the working-directory .env
- **GIVEN** the shell did not export `OPENAI_API_KEY`, and `.env` in the working directory contains `OPENAI_API_KEY=sk-test`
- **WHEN** the operator runs `nereus serve`
- **THEN** the server starts, `OPENAI_API_KEY` is available in the process environment, and the UI shows OpenAI as configured

#### Scenario: Exported variables win over the file
- **GIVEN** the shell exported `OPENAI_API_KEY=from-shell` and `.env` contains `OPENAI_API_KEY=from-file`
- **WHEN** the operator runs `nereus serve`
- **THEN** the process environment keeps `from-shell`; the file value is not applied

#### Scenario: No default file present
- **GIVEN** there is no `.env` in the working directory and no `--env-file` flag
- **WHEN** the operator runs `nereus serve`
- **THEN** the server starts normally, behaving as it did before this change

### Requirement: Explicit env file path
The serve command SHALL accept `--env-file <path>` naming the file to load
instead of the working-directory default. A missing or unreadable explicitly
requested file MUST be a startup failure: a readable error naming the path,
a non-zero exit, and no listening server.

#### Scenario: Custom path loads
- **WHEN** the operator runs `nereus serve --env-file ./deploy/secrets.env` and the file exists
- **THEN** the variables in that file are loaded under the same precedence rules, and the server starts

#### Scenario: Explicit path missing
- **WHEN** the operator runs `nereus serve --env-file ./nope.env` and the file does not exist
- **THEN** serve exits non-zero with a readable error naming `./nope.env`, and no server listens

### Requirement: Malformed env file is rejected
A malformed line in the loaded file MUST fail startup with a readable error
naming the file and line number. The error and logs MUST NOT include any
variable value from the file. The process exits non-zero and no server
listens.

#### Scenario: Bad line stops startup
- **WHEN** the loaded env file contains a line that is not a valid `KEY=VALUE` assignment
- **THEN** serve exits non-zero with an error naming the file and the offending line number, without echoing the line's value, and no server listens

### Requirement: Loaded keys serve agent runs
After a successful load, provider credentials resolved from the environment
by the ADK runtime and the provider "Configured" state shown in the UI SHALL
reflect values loaded from the env file. Because the load happens once per
process start, editing the file takes effect only after a restart; a restart
mid-operation leaves runs to the existing checkpoint and retry behavior.

#### Scenario: Run uses a file-provided key
- **GIVEN** `.env` provides `GOOGLE_API_KEY` and no agent run has executed yet
- **WHEN** the server starts and an agent with a Gemini model is woken
- **THEN** the run resolves its credential from the environment like any exported key would

#### Scenario: File edits require a restart
- **GIVEN** the server is running with keys loaded from `.env`
- **WHEN** the operator edits `.env` while the server runs
- **THEN** nothing changes until the next restart, at which point the file is read afresh