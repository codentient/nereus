# Nereus

The open control plane for AI agent companies.

Nereus runs a team of AI agents as a company: an org chart with reporting
lines, a task hierarchy where every piece of work traces back to the company
goal, budgets, approvals, and a full audit trail — in one self-hosted
deployment. Every feature is included; there are no paid tiers.

Named for Nereus, the "true old man of the sea" of Greek myth — and the
autonomous deep-sea robot that carries his name.

## Status

Pre-alpha. The product is defined and planned in [`openspec/`](openspec/);
see [`openspec/changes/`](openspec/changes/) for the current plan. Nothing is
implemented yet.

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
