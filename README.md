# Nereus

The open control plane for AI agent companies.

Nereus runs a team of AI agents as a company: an org chart with reporting
lines, a task hierarchy where every piece of work traces back to the company
goal, budgets, approvals, and a full audit trail — in one self-hosted
deployment. Every feature is included; there are no paid tiers.

Named for Nereus, the "true old man of the sea" of Greek myth — and the
autonomous deep-sea robot that carries his name.

## Status

Pre-alpha. Everything in the [`openspec/`](openspec/) plan is implemented:
companies, org charts, task hierarchies, budgets, approvals, and a full audit
trail, with agents running on [Google ADK](https://google.github.io/adk-go/)
behind an HTML-over-HTMX control plane. See
[`openspec/changes/`](openspec/changes/) for the plan and its task list.

## Quickstart

Requires Go 1.27 or newer. From a checkout:

```sh
go build -o nereus ./cmd/nereus
./nereus serve --addr 127.0.0.1:8080 --data-dir ./data
```

Open <http://127.0.0.1:8080>, create a company, and hire agents on its org chart. Each agent
names the provider and model its runs use. All state lives in one SQLite file under the data
directory.

The static landing page lives in [`site/`](site/); it needs no server and deploys as-is to
GitHub Pages.

### API keys

A run needs its provider's API key in the environment: `GOOGLE_API_KEY`
(or `GEMINI_API_KEY`) for Gemini, `OPENAI_API_KEY` for OpenAI,
`ANTHROPIC_API_KEY` for Anthropic. Export them in the shell, or let nereus
load a dotenv file at startup — `.env` in the directory you run the server
from, or any path via `--env-file <path>`:

```sh
printf 'GOOGLE_API_KEY=your-key\n' > .env
./nereus serve --addr 127.0.0.1:8080 --data-dir ./data
```

Variables already exported in the shell always win; the file only fills
unset ones. The file is read once at startup: edit it and restart to apply
changes. `.env` is gitignored — keep it that way.

Supported syntax: `KEY=VALUE` lines (whitespace around `=` is allowed), `#`
comments, an optional `export` prefix, and single-quoted (literal) or
double-quoted values with `\n`, `\t`, `\"`, and `\\` escapes. A bare value
ends at the first `#`, so quote values containing one. `$` is an ordinary
character — there is no variable expansion. Anything else fails startup at
the offending line number, and values are never echoed into errors or logs.

## Stack

- **Go** — a single binary with no external services to install or operate.
- **Google ADK** (`adk-go`) — every employee is an ADK agent: instructions,
  tools, and model defined per agent.
- **Checkpointed execution** — agent work records every step as it completes;
  a crash interrupts the run for retry instead of losing it, and approval
  waits cost nothing while they wait.
- **HTML over HTMX** — server-rendered HTML fragments with live updates over
  SSE; no SPA build step.

## License

Apache License 2.0 with the Commons Clause: the source is open and every
feature is free, but the software itself may not be sold — see
[LICENSE](LICENSE). Products that add substantial value on top of Nereus may
be sold, including as a service.
